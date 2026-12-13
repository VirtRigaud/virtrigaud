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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// Files written by clock-keys.
const (
	// clockResetIssuerFile is the development reset issuer (private).
	clockResetIssuerFile = "reset-issuer.pem"
	// clockResetPinsFile is the hosts' reset-pins trust file (public).
	clockResetPinsFile = "reset-pins"
	// clockTimePinsFile is the hosts' time-pins trust file (public).
	clockTimePinsFile = "time-pins"
	// clockPinPeriod is the cryptoperiod written into the pins; an
	// enrolment caps it at its own bound when it takes them.
	clockPinPeriod = 365 * 24 * time.Hour
)

// runClockKeys writes, into an empty directory, the development clock-floor
// reset custody of a lab install: a reset issuer, one Ed25519 key file per
// time source (time-<name>.pem), and the matching public pin files for the
// hosts' trust configuration (reset-pins, time-pins). It prints the
// manager flags that name them.
func runClockKeys(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("clock-keys", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "empty output directory (created with mode 0700)")
	resetSources := fs.String("reset-sources", "reset-a,reset-b", "comma-separated reset time source names")
	proofSources := fs.String("proof-sources", "proof-a", "comma-separated time proof source names (none: empty)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("-out is required")
	}
	reset, proof := splitNames(*resetSources), splitNames(*proofSources)
	if len(reset) == 0 {
		return errors.New("-reset-sources names no source")
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", *out, err)
	}
	if entries, err := os.ReadDir(*out); err != nil {
		return fmt.Errorf("read %s: %w", *out, err)
	} else if len(entries) != 0 {
		return fmt.Errorf("%s is not empty: keys are never overwritten", *out)
	}
	now := time.Now().UTC()
	until := now.Add(clockPinPeriod).Format(time.RFC3339)

	issuer, err := operation.GenerateResetIssuer(now)
	if err != nil {
		return fmt.Errorf("generate the reset issuer: %w", err)
	}
	issuerPath := filepath.Join(*out, clockResetIssuerFile)
	if err := os.WriteFile(issuerPath, issuer, 0o600); err != nil {
		return fmt.Errorf("write the reset issuer: %w", err)
	}
	if _, err := operation.ParseResetIssuer(issuer); err != nil {
		return fmt.Errorf("the reset issuer does not parse back: %w", err)
	}
	spki, err := resetIssuerSPKIDigest(issuer)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, clockResetPinsFile), []byte(spki+" "+until+"\n"), 0o644); err != nil { // #nosec G306 -- public trust file
		return fmt.Errorf("write %s: %w", clockResetPinsFile, err)
	}

	var pins strings.Builder
	flags := []string{"--" + fencing.DevResetIssuerFileFlagName + "=" + issuerPath}
	for _, s := range []struct {
		names []string
		flag  string
	}{{reset, fencing.DevResetTimeSourceFlagName}, {proof, fencing.DevTimeProofSourceFlagName}} {
		for _, name := range s.names {
			path := filepath.Join(*out, "time-"+name+".pem")
			pub, err := writeTimeSourceKey(path)
			if err != nil {
				return fmt.Errorf("time source %s: %w", name, err)
			}
			if _, err := fencing.LoadDevTimeSource(name, path); err != nil {
				return fmt.Errorf("time source %s does not load back: %w", name, err)
			}
			fmt.Fprintf(&pins, "%s %s %s\n", name, hex.EncodeToString(pub), until)
			flags = append(flags, "--"+s.flag+"="+name+"="+path)
		}
	}
	if err := os.WriteFile(filepath.Join(*out, clockTimePinsFile), []byte(pins.String()), 0o644); err != nil { // #nosec G306 -- public trust file
		return fmt.Errorf("write %s: %w", clockTimePinsFile, err)
	}
	if len(reset) < 2 {
		flags = append(flags, "--"+fencing.DevResetSingleTimeSourceFlagName)
	}
	if _, err := fmt.Fprintln(stdout, strings.Join(flags, " ")); err != nil {
		return fmt.Errorf("write the flags: %w", err)
	}
	return nil
}

// splitNames splits a comma-separated list, dropping empty entries.
func splitNames(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// resetIssuerSPKIDigest returns the hex SHA-256 digest of the DER
// SubjectPublicKeyInfo of a reset issuer file's certificate (the pin).
func resetIssuerSPKIDigest(issuer []byte) (string, error) {
	rest := issuer
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return "", errors.New("the reset issuer file holds no certificate")
		}
		if b.Type != operation.ResetIssuerCertPEMType {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return "", fmt.Errorf("parse the reset issuer certificate: %w", err)
		}
		d := sha256.Sum256(c.RawSubjectPublicKeyInfo)
		return hex.EncodeToString(d[:]), nil
	}
}

// writeTimeSourceKey writes a new PKCS#8 Ed25519 key (PEM "PRIVATE KEY",
// mode 0600) to path and returns its public key.
func writeTimeSourceKey(path string) (ed25519.PublicKey, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return pub, nil
}
