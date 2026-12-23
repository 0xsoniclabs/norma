// Copyright 2024 Fantom Foundation
// This file is part of Norma System Testing Infrastructure for Sonic.
//
// Norma is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Norma is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Norma. If not, see <http://www.gnu.org/licenses/>.

//go:build unix

package cloud

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShield_KeepsTheTerminalsSignalsFromCommands_OnlyDuringTeardown(t *testing.T) {
	tests := map[string]bool{"running": false, "tearing down": true}
	for name, tearingDown := range tests {
		t.Run(name, func(t *testing.T) {
			r := &run{tearingDown: tearingDown}

			cmd := r.shield(exec.Command("true"))

			require.Equal(t, tearingDown, cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid)
		})
	}
}
