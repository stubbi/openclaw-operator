/*
Copyright 2026 Paperclip Inc.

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

package json5

import (
	"errors"
	"strings"
	"testing"
)

func TestParseNestingLimit(t *testing.T) {
	const maxDepth = 256
	for _, tc := range []struct {
		name       string
		open       string
		close      string
		repeat     int
		extraOpen  string
		extraClose string
	}{
		{name: "arrays", open: "[", close: "]", repeat: maxDepth, extraOpen: "[", extraClose: "]"},
		{name: "objects", open: "{x:", close: "}", repeat: maxDepth, extraOpen: "{x:", extraClose: "}"},
		{name: "mixed", open: "{x:[", close: "]}", repeat: maxDepth / 2, extraOpen: "{x:", extraClose: "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := strings.Repeat(tc.open, tc.repeat)
			suffix := strings.Repeat(tc.close, tc.repeat)
			if _, err := Parse([]byte(prefix + "0" + suffix)); err != nil {
				t.Fatalf("expected %d nesting levels to parse: %v", maxDepth, err)
			}

			value, err := Parse([]byte(prefix + tc.extraOpen + "0" + tc.extraClose + suffix))
			var syntaxErr *SyntaxError
			if !errors.As(err, &syntaxErr) || !strings.Contains(syntaxErr.Error(), "maximum nesting depth of 256 exceeded") {
				t.Fatalf("expected a nesting depth syntax error, got %v", err)
			}
			if value != nil || syntaxErr.Offset != int64(len(prefix)) {
				t.Fatalf("expected rejection at the first excessive opening delimiter, got offset %d", syntaxErr.Offset)
			}
		})
	}
}

func TestParseRejectsDecimalDigitEscapes(t *testing.T) {
	for _, quote := range []string{"'", "\""} {
		for _, digit := range "123456789" {
			input := quote + "\\" + string(digit) + quote
			var syntaxErr *SyntaxError
			if value, err := Parse([]byte(input)); !errors.As(err, &syntaxErr) {
				t.Errorf("Parse(%q) = (%v, %v), want a syntax error", input, value, err)
			}
		}
	}
}

func TestParseKeepsValidStringEscapes(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{input: "'\\0'", want: "\x00"},
		{input: "'\\q'", want: "q"},
		{input: "'\\\\1'", want: "\\1"},
		{input: "'\\x31'", want: "1"},
	} {
		if got, err := Parse([]byte(tc.input)); err != nil || got != tc.want {
			t.Errorf("Parse(%q) = (%q, %v), want %q", tc.input, got, err, tc.want)
		}
	}
	if value, err := Parse([]byte("'\\01'")); err == nil {
		t.Errorf("expected a zero escape followed by a digit to fail, got %q", value)
	}
}

func TestParseLineSeparatorsInStrings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		separator    string
		allowLiteral bool
	}{
		{name: "LF", separator: "\n"},
		{name: "CR", separator: "\r"},
		{name: "CRLF", separator: "\r\n"},
		{name: "Unicode line separator", separator: "\u2028", allowLiteral: true},
		{name: "Unicode paragraph separator", separator: "\u2029", allowLiteral: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, quote := range []string{"'", "\""} {
				want := "first" + tc.separator + "second"
				input := quote + want + quote
				got, err := Parse([]byte(input))
				if tc.allowLiteral {
					if err != nil || got != want {
						t.Errorf("Parse(%q) = (%#v, %v), want %q", input, got, err, want)
					}
				} else {
					var syntaxErr *SyntaxError
					if !errors.As(err, &syntaxErr) {
						t.Errorf("Parse(%q) = (%#v, %v), want a syntax error", input, got, err)
					}
				}

				continuation := quote + "first\\" + tc.separator + "second" + quote
				if value, err := Parse([]byte(continuation)); err != nil || value != "firstsecond" {
					t.Errorf("Parse(%q) = (%#v, %v), want firstsecond", continuation, value, err)
				}
			}
		})
	}
}
