// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package linkheader

import (
	"reflect"
	"testing"
)

func TestSplit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  string
		want   []string
		wantOK bool
	}{
		{
			name:   "single link",
			input:  `<https://example.com/v2/repo/tags/list?n=100&last=a>; rel="next"`,
			want:   []string{`<https://example.com/v2/repo/tags/list?n=100&last=a>; rel="next"`},
			wantOK: true,
		},
		{
			name:   "comma inside angle brackets and quotes",
			input:  `<https://example.com/a,b>; rel="next,last"; title="x, \"y\"", <https://example.com/c>; rel="prev"`,
			want:   []string{`<https://example.com/a,b>; rel="next,last"; title="x, \"y\""`, `<https://example.com/c>; rel="prev"`},
			wantOK: true,
		},
		{name: "empty entry", input: `<https://example.com/a>, `, wantOK: false},
		{name: "unclosed quote", input: `<https://example.com/a>; rel="next`, wantOK: false},
		{name: "unclosed angle", input: `<https://example.com/a`, wantOK: false},
		{name: "nested angle", input: `<<https://example.com/a>>`, wantOK: false},
		{name: "stray closing angle", input: `https://example.com/a>`, wantOK: false},
		{name: "dangling escape", input: `<https://example.com/a>; title="\`, wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := Split(tc.input)
			if ok != tc.wantOK {
				t.Fatalf("Split(%q) ok = %v, want %v", tc.input, ok, tc.wantOK)
			}
			if tc.wantOK && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Split(%q) = %#v, want %#v", tc.input, got, tc.want)
			}
		})
	}
}
