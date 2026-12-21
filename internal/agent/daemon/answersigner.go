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

package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/answersigner"
	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
)

// answerSignerPollEvery is how often the start-up tries the host answer
// signer again while it is not reachable.
const answerSignerPollEvery = 2 * time.Second

// errAnswerSignerNotConfigured refuses an identity whose certificate binds a
// host answer key on an agent configured with no answer signer.
var errAnswerSignerNotConfigured = errors.New("the host certificate binds a host answer key and no host answer signer is configured (--" +
	config.FlagAnswerSignerSocket + ")")

// bindAnswerSigner gives id its host answer signer when id's enrolment binds
// a host answer key (development builds): it checks that the agent cannot
// read the answer key file, reaches the answer signer (waiting for it while
// wait, as the start-up does for the host key signer), and binds it; a
// signer that serves another key is refused. Nothing is done for an
// enrolment that binds no answer key: it signs with the host key, as before
// the transition. Every failure leaves the identity unusable for answers, so
// the caller refuses it: there is no fallback to the host key.
func (d *daemon) bindAnswerSigner(ctx, run context.Context, id *trust.Identity, wait bool) error {
	if !id.AnswerKeyBound() {
		return nil
	}
	cfg := d.o.Config
	if !config.DevBuild || cfg.AnswerSignerSocket == "" {
		return errAnswerSignerNotConfigured
	}
	// Never skipped: an empty key file is refused by the check itself.
	if err := hostcheck.CheckHostKeyUnreadable(d.o.Probe, cfg.PKIDir(), cfg.AnswerSignerKeyFile); err != nil {
		return fmt.Errorf("host answer key: %w", err)
	}
	uid := d.answerSignerUID
	if uid == nil {
		resolved, err := signer.ResolveUID(cfg.AnswerSignerUser)
		if err != nil {
			return fmt.Errorf("host answer signer user: %w", err)
		}
		uid = &resolved
	}
	if *uid == 0 || *uid == d.uid || *uid == d.signerUID {
		return fmt.Errorf("the host answer signer's user (uid %d) must be neither root, the agent's user nor the host key signer's user", *uid)
	}
	o := answersigner.ClientOptions{Socket: cfg.AnswerSignerSocket, ServerUID: *uid, Lifetime: run}
	var c *answersigner.Client
	var err error
	if wait {
		c, err = answersigner.ConnectWithRetry(ctx, o, answerSignerPollEvery, func(err error) {
			d.log.Info("waiting for the host answer signer", "error", err.Error())
		})
	} else {
		c, err = answersigner.Connect(ctx, o)
	}
	if err != nil {
		return fmt.Errorf("reach the host answer signer: %w", err)
	}
	return id.BindAnswerSigner(c)
}
