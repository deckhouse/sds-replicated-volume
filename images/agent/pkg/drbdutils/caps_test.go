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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDetectCapabilities(t *testing.T) {
	before := FlantExtensionsSupported
	t.Cleanup(func() { FlantExtensionsSupported = before })
	var logs bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	status := func(context.Context, string) (StatusResult, error) {
		return nil, errors.New("initial module load failed")
	}
	for _, tc := range []struct {
		name    string
		headers []string
		want    bool
	}{
		{"late Flant module", []string{"", "version: 8.4.11", "version: 9.2.19-flant.22 (api:2/proto:118-124)"}, true},
		{"upstream module", []string{"version: 9.2.19"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs.Reset()
				FlantExtensionsSupported = !tc.want
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				i := 0
				err := DetectCapabilities(ctx, status, func() (string, error) {
					if i == 0 && !strings.Contains(logs.String(), "initial module load failed") {
						t.Fatal("status failure was not logged before the first read")
					}
					header := tc.headers[i]
					i++
					if header == "" {
						return "", os.ErrNotExist
					}
					return parseDRBDVersion(header)
				})
				if err != nil || FlantExtensionsSupported != tc.want || i != len(tc.headers) {
					t.Fatalf("reads=%d supported=%t err=%v", i, FlantExtensionsSupported, err)
				}
			})
		})
	}
	t.Run("diagnostics until shutdown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs.Reset()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			err := DetectCapabilities(ctx, status, func() (string, error) {
				switch elapsed := time.Since(start); {
				case elapsed < 65*time.Second:
					return "", os.ErrNotExist
				case elapsed < 70*time.Second:
					return "", &os.PathError{Op: "read", Path: procDRBDPath, Err: os.ErrPermission}
				case elapsed < 75*time.Second:
					return parseDRBDVersion("version: 9.invalid")
				case elapsed < 80*time.Second:
					return "8.4.11", nil
				default:
					cancel()
					return "8.4.11", nil
				}
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
			for msg, want := range map[string]int{
				"initial module load failed": 1,
				"/proc/drbd is missing":      2,
				"read /proc/drbd":            1,
				"unparsable /proc/drbd":      1,
				"found DRBD 8.4.11":          1,
			} {
				if got := strings.Count(logs.String(), msg); got != want {
					t.Errorf("expected %q %d times, got %d:\n%s", msg, want, got, logs.String())
				}
			}
		})
	})
}
