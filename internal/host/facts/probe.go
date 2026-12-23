// Copyright 2026 Li Qiankun
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package facts

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/qiankunli/hostel/protocol"
)

type ObservedInt = protocol.ObservedInt
type ObservedString = protocol.ObservedString
type RuntimeFacts = protocol.RuntimeFacts
type CapabilityFacts = protocol.CapabilityFacts
type ProcessFacts = protocol.ProcessFacts
type SecurityModuleFacts = protocol.SecurityModuleFacts
type NamespaceLimitFacts = protocol.NamespaceLimitFacts
type KernelFeatureFacts = protocol.KernelFeatureFacts
type PtraceFacts = protocol.PtraceFacts
type SystemFacts = protocol.SystemFacts
type ProbeReport = protocol.ProbeReport

// DiscoverExecutable records packaging facts before any runtime prerequisite
// is considered. A helper can therefore be present and executable even when a
// separate ptrace or namespace probe prevents its smoke test from running.
func DiscoverExecutable(configured string) ProbeReport {
	report := ProbeReport{ConfiguredPath: configured}
	resolved, err := exec.LookPath(configured)
	if err != nil {
		report.Error = "find binary: " + err.Error()
		resolved = existingCommandPath(configured)
		if resolved == "" {
			return report
		}
	}
	abs, absErr := filepath.Abs(resolved)
	if absErr != nil {
		report.Error = "resolve binary: " + absErr.Error()
		return report
	}
	report.ResolvedPath = abs
	info, statErr := os.Stat(abs)
	if statErr != nil {
		report.Error = "stat binary: " + statErr.Error()
		return report
	}
	report.Exists = true
	report.Executable = !info.IsDir() && info.Mode().Perm()&0o111 != 0
	if !report.Executable && err == nil {
		report.Error = "binary is not executable"
	}
	return report
}

func existingCommandPath(configured string) string {
	if strings.ContainsRune(configured, os.PathSeparator) {
		if _, err := os.Stat(configured); err == nil {
			return configured
		}
		return ""
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, configured)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func WithExecutionProbe(discovery, execution ProbeReport) ProbeReport {
	execution.ConfiguredPath = discovery.ConfiguredPath
	execution.ResolvedPath = discovery.ResolvedPath
	execution.Exists = discovery.Exists
	execution.Executable = discovery.Executable
	return execution
}

func RunExecProbe(cmd *exec.Cmd) ProbeReport {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	started := time.Now()
	err := cmd.Run()
	report := ProbeReport{
		Attempted:  true,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMS: time.Since(started).Milliseconds(),
	}
	if err == nil {
		code := 0
		report.ExitCode = &code
		return report
	}
	report.Error = err.Error()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		report.ExitCode = &code
	}
	return report
}
