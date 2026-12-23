/*
Copyright 2026 Flant JSC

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

package drbdutils

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
)

// FlantExtensionsSupported indicates whether the running DRBD kernel module
// is a Flant build that supports quorum-dynamic-voters and non-voting options.
// Detected once at startup via DetectCapabilities().
var FlantExtensionsSupported bool

const procDRBDPath = "/proc/drbd"

var versionHeader = regexp.MustCompile(`^version:\s+([0-9]+\.[0-9]+(?:\.[0-9]+)*(?:[-+][^\s]+)?)(?:\s|$)`)

// DetectCapabilities triggers module loading, then waits for DRBD 9 before
// publishing the process-wide capability flags. Bashible may still be building
// it or replacing the in-tree DRBD 8 when the agent starts.
func DetectCapabilities(
	ctx context.Context,
	status func(context.Context, string) (StatusResult, error),
	readVersion func() (string, error),
) error {
	// drbdsetup status triggers a module load if the module is available.
	if _, err := status(ctx, ""); err != nil {
		slog.WarnContext(ctx, "DRBD capability detection: initial drbdsetup status failed", "err", err)
	}
	return waitForDRBD9(ctx, readVersion)
}

func waitForDRBD9(ctx context.Context, readVersion func() (string, error)) error {
	var lastState string
	var lastLog time.Time
	return wait.PollUntilContextCancel(ctx, 5*time.Second, true, func(context.Context) (bool, error) {
		version, err := readVersion()
		if err == nil && strings.HasPrefix(version, "9.") {
			FlantExtensionsSupported = strings.Contains(version, "-flant")
			return true, nil
		}
		state := "found DRBD " + version
		if errors.Is(err, os.ErrNotExist) {
			state = procDRBDPath + " is missing"
		} else if err != nil {
			state = err.Error()
		}
		if state != lastState || time.Since(lastLog) >= time.Minute {
			slog.InfoContext(ctx, "Waiting for bashible to build and load DRBD 9", "state", state)
			lastState, lastLog = state, time.Now()
		}
		return false, nil
	})
}

// ReadDRBDVersion extracts the kernel module version from the first line of /proc/drbd.
func ReadDRBDVersion() (string, error) {
	f, err := os.Open(procDRBDPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() && scanner.Err() != nil {
		return "", scanner.Err()
	}

	return parseDRBDVersion(scanner.Text())
}

func parseDRBDVersion(line string) (string, error) {
	match := versionHeader.FindStringSubmatch(line)
	if match == nil {
		return "", fmt.Errorf("unparsable %s header: %.120q", procDRBDPath, line)
	}
	return match[1], nil
}
