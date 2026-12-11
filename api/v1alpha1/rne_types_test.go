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

package v1alpha1

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateEvictionMessage(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"empty", "", ""},
		{"at byte limit", strings.Repeat("é", 512), strings.Repeat("é", 512)},
		{"ASCII overflow", strings.Repeat("x", 1025), strings.Repeat("x", 1021) + "..."},
		{"multibyte overflow", strings.Repeat("é", 512) + "x", strings.Repeat("é", 510) + "..."},
		{"three byte rune", strings.Repeat("中", 342), strings.Repeat("中", 340) + "..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateEvictionMessage(tc.input)
			if got != tc.want {
				t.Errorf("unexpected truncated message: got %q, want %q", got, tc.want)
			}
			if len(got) > 1024 || !utf8.ValidString(got) {
				t.Errorf("message must fit 1024 UTF-8 bytes")
			}
		})
	}
}
