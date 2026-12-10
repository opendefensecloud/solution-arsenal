// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"
)

func TestTruncateName(t *testing.T) {
	t.Parallel()

	t.Run("returns the name unchanged when it fits", func(t *testing.T) {
		t.Parallel()
		if got := truncateName("short-name", 63); got != "short-name" {
			t.Errorf("got %q, want %q", got, "short-name")
		}
	})

	t.Run("truncates and appends a hash suffix when too long", func(t *testing.T) {
		t.Parallel()
		name := strings.Repeat("a", 100)
		got := truncateName(name, 63)
		if len(got) != 63 {
			t.Errorf("got length %d, want 63", len(got))
		}
		if !strings.HasPrefix(got, strings.Repeat("a", 54)+"-") {
			t.Errorf("got %q, want prefix of 54 a's followed by '-'", got)
		}
	})

	t.Run("is deterministic for the same input", func(t *testing.T) {
		t.Parallel()
		name := strings.Repeat("b", 100)
		first := truncateName(name, 63)
		second := truncateName(name, 63)
		if first != second {
			t.Error("truncateName should be deterministic")
		}
	})

	t.Run("clamps maxLen below 10 up to 10", func(t *testing.T) {
		t.Parallel()
		name := strings.Repeat("c", 20)
		got := truncateName(name, 3)
		if len(got) != 10 {
			t.Errorf("got length %d, want 10", len(got))
		}
	})
}

func TestNextBootstrapVersion(t *testing.T) {
	tests := []struct {
		name string
		prev int64
		tags []string
		want int64 // 0: an error is expected
	}{
		{name: "first render, empty repository", prev: 0, want: 1},
		{name: "next render counts on", prev: 3, tags: []string{"v0.0.3"}, want: 4},
		{name: "status lost, old tags left", prev: 0, tags: []string{"v0.0.2", "v0.0.7", "v0.0.5"}, want: 8},
		{name: "status restored from a backup, newer tags left", prev: 2, tags: []string{"v0.0.2", "v0.0.9"}, want: 10},
		{name: "status above the tags is never lowered", prev: 9, tags: []string{"v0.0.2"}, want: 10},
		{name: "compares as numbers", prev: 0, tags: []string{"v0.0.9", "v0.0.10"}, want: 11},
		{
			name: "other tags are ignored", prev: 1,
			tags: []string{"latest", "v0.1.50", "v0.0.50-ab12", "v0.0.", "v0.0.+60", "v0.0.-60", "0.0.70", "sha256-ab.sig"},
			want: 2,
		},
		{name: "highest int64 leaves no version", prev: 0, tags: []string{"v0.0.9223372036854775807"}, want: 0},
		{name: "a tag above int64 leaves no version", prev: 0, tags: []string{"v0.0.9223372036854775808"}, want: 0},
		{name: "status at the highest int64 leaves no version", prev: 9223372036854775807, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := nextBootstrapVersion(tt.prev, tt.tags)
			if got != tt.want || (err != nil) != (tt.want == 0) {
				t.Errorf("nextBootstrapVersion(%d, %v) = %d, %v, want %d", tt.prev, tt.tags, got, err, tt.want)
			}
		})
	}
}
