//go:build virtrigaud_dev

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/answersigner"
	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/version"
)

// answerSignerCommand runs the host answer signer (development builds): run
// serves the host answer key over a Unix socket to the agent's user; keygen
// makes the key for an enrolment and writes its public half for enroll csr
// --answer-public-key-file. Both run as the answer signer's own user, never
// root, and never as the agent's or the host key signer's user. Exit status
// 0 on success, 1 when refused or failed, 2 for bad flags.
func answerSignerCommand(args []string, log logr.Logger, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: vrtg-agent answer-signer run|keygen [flags]")
		return 2
	}
	switch args[0] {
	case "run":
		return answerSignerRun(args[1:], log, stderr)
	case "keygen":
		return answerSignerKeygen(args[1:], log, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stderr, "unknown answer-signer command %q\n", args[0])
	return 2
}

// answerSignerUsers resolves and checks the users: the caller is neither
// root nor the agent's nor the host key signer's user.
func answerSignerUsers(log logr.Logger, agentUser, signerUser string) (own, agentUID uint32, ok bool) {
	own = signer.EUID()
	if own == 0 {
		log.Error(errors.New("the answer signer runs as root"), "refused; run it as its own unprivileged user")
		return 0, 0, false
	}
	agentUID, err := signer.ResolveUID(agentUser)
	if err != nil {
		log.Error(err, "agent user")
		return 0, 0, false
	}
	signerUID, err := signer.ResolveUID(signerUser)
	if err != nil {
		log.Error(err, "host key signer user")
		return 0, 0, false
	}
	if agentUID == own || signerUID == own {
		log.Error(errors.New("the answer signer's user is the agent's or the host key signer's"), "refused; the three must be different users")
		return 0, 0, false
	}
	return own, agentUID, true
}

// answerSignerRun serves the host answer key.
func answerSignerRun(args []string, log logr.Logger, stderr io.Writer) int {
	fs := flag.NewFlagSet("answer-signer run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	socket := fs.String("socket", config.DefaultAnswerSignerSocket, "the Unix socket to serve (its directory: owned by the answer signer's user, no access for others)")
	keyFile := fs.String("key-file", config.DefaultAnswerSignerKeyFile, "the host answer key file (owned by the answer signer's user, mode 0600)")
	agentUser := fs.String("agent-user", defaultSignerAgentUser, "the only user served (name or uid)")
	signerUser := fs.String("signer-user", config.DefaultSignerUser, "the host key signer's user (name or uid); never this process's user")
	perSecond := fs.Float64("max-signs-per-second", answersigner.DefaultSignsPerSecond, "the sustained rate limit")
	burst := fs.Int("sign-burst", answersigner.DefaultSignBurst, "the burst size")
	every := fs.Duration("log-interval", answersigner.DefaultLogInterval, "how often the signature counters are logged")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	for name, p := range map[string]string{"socket": *socket, "key-file": *keyFile} {
		if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p {
			log.Error(fmt.Errorf("--%s must be a clean absolute path", name), "invalid configuration")
			return 2
		}
	}
	if *perSecond <= 0 || *burst < 1 || *every <= 0 {
		log.Error(errors.New("the rate limit and the log interval must be positive"), "invalid configuration")
		return 2
	}
	own, agentUID, ok := answerSignerUsers(log, *agentUser, *signerUser)
	if !ok {
		return 1
	}
	log.Info("starting host answer signer", "version", version.String(), "agentUid", agentUID)
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	if err := answersigner.Run(context.Background(), answersigner.RunOptions{SocketPath: *socket, KeyFile: *keyFile, OwnerUID: own,
		AgentUID: agentUID, SignsPerSecond: *perSecond, SignBurst: *burst, LogInterval: *every, Notifier: systemd.NewNotifier(),
		Log: log}, signals); err != nil {
		log.Error(err, "the host answer signer stopped")
		return 1
	}
	return 0
}

// answerSignerKeygen makes the host answer key (never replacing one) and
// writes its public half.
func answerSignerKeygen(args []string, log logr.Logger, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("answer-signer keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keyFile := fs.String("key-file", config.DefaultAnswerSignerKeyFile, "the host answer key file: created when absent (mode 0600, in a directory private to the answer signer's user), never replaced")
	out := fs.String("public-key-out", "", "where to write the public key, PEM (a new file, mode 0644), for enroll csr --answer-public-key-file")
	agentUser := fs.String("agent-user", defaultSignerAgentUser, "the agent's user (name or uid); never this process's user")
	signerUser := fs.String("signer-user", config.DefaultSignerUser, "the host key signer's user (name or uid); never this process's user")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *out == "" || !filepath.IsAbs(*keyFile) || filepath.Clean(*keyFile) != *keyFile {
		log.Error(errors.New("--public-key-out is required and --key-file must be a clean absolute path"), "invalid configuration")
		return 2
	}
	own, _, ok := answerSignerUsers(log, *agentUser, *signerUser)
	if !ok {
		return 1
	}
	pub, created, err := answersigner.Keygen(*keyFile, *out, own)
	if err != nil {
		log.Error(err, "host answer key")
		return 1
	}
	pin, err := hostidentity.SPKIPin(pub)
	if err != nil {
		log.Error(err, "key pin")
		return 1
	}
	log.Info("host answer key ready", "createdKey", created, "keyPin", pin)
	_, _ = fmt.Fprintf(stdout, "host answer key %s (pin %s); pass --answer-public-key-file %s to vrtg-agent enroll csr\n",
		map[bool]string{true: "created", false: "already present"}[created], pin, *out)
	return 0
}
