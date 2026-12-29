// Package helper runs the privileged helper binary (cmd/poolctl,
// installed with a NOPASSWD sudoers entry) for root-only steps of the
// web setup: mapping a network drive and prepping the pool directory.
package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Run invokes helperPath with the given subcommand and args (e.g.
// "mount", "cifs://server/share", "user", "pass"), returning the JSON
// result the helper prints.
func Run(helperPath string, sub string, args ...string) (*Result, error) {
	full := append([]string{sub}, args...)
	cmd := exec.Command("sudo", append([]string{"-n", helperPath}, full...)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	var errb bytes.Buffer
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("helper %s: %v: %s", sub, err, strings.TrimSpace(errb.String()))
	}
	var r Result
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil {
		return nil, fmt.Errorf("helper %s: bad JSON: %s", sub, out.String())
	}
	return &r, nil
}

// Result is the JSON every poolctl subcommand prints.
type Result struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	Mounted string `json:"mounted,omitempty"`
	Mounts  string `json:"mounts,omitempty"`
}

// ContextRun is like Run with a deadline (used by the API so a stuck
// sudo doesn't hang the wizard).
func ContextRun(ctx context.Context, helperPath string, sub string, args ...string) (*Result, error) {
	full := append([]string{sub}, args...)
	cmd := exec.CommandContext(ctx, "sudo", append([]string{"-n", helperPath}, full...)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	var errb bytes.Buffer
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("helper %s: %v: %s", sub, err, strings.TrimSpace(errb.String()))
	}
	var r Result
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil {
		return nil, fmt.Errorf("helper %s: bad JSON: %s", sub, out.String())
	}
	return &r, nil
}

var _ = os.Getenv // (helperPath comes from config)
