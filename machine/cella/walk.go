// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package cella

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"latere.ai/x/topos/machine"
)

// walkTimeout is Cella's bound on one walk's session. A walk hashes at
// most the bytes its request names, the copy's 256 MiB, which a
// sandbox's disk reads in seconds.
const walkTimeout = 5 * time.Minute

var _ machine.Walker = (*Machine)(nil)

// Walk lists the regular files of the sandbox's working directory with
// their digests, in the sandbox, where the files are (spec 073): the
// helper runs machine.WalkFS over the working directory with the
// deny-list's paths hidden. The request travels as JSON on the session's
// input and the result as JSON on its output, as a search's do.
func (m *Machine) Walk(ctx context.Context, q machine.WalkRequest) (machine.WalkResult, error) {
	t, err := m.resolve(m.Info().Workdir)
	if err != nil {
		return machine.WalkResult{}, err
	}
	body, err := json.Marshal(q, toHelper)
	if err != nil {
		return machine.WalkResult{}, fmt.Errorf("machine: encode the walk: %w", err)
	}
	resp, err := m.ask(ctx, "walk", t.abs, walkTimeout, body)
	if err != nil {
		return machine.WalkResult{}, err
	}
	if resp.Error != nil {
		return machine.WalkResult{}, resp.Error.err("walk", t.abs)
	}
	if resp.Walk == nil {
		return machine.WalkResult{}, errors.New("machine: the helper answered no walk")
	}
	return *resp.Walk, nil
}
