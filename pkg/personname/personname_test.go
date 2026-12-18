package personname

import (
	"errors"
	"strings"
	"testing"

	"github.com/monzo/terrors"
)

func TestTidyAccepts(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "Ada Lovelace", "Ada Lovelace"},
		{"surrounding spaces trimmed", "  Ada  ", "Ada"},
		{"accents and other scripts", "Zoë 山田", "Zoë 山田"},
		{"Persian name with a zero-width non-joiner", "مهر\u200cنوش", "مهر\u200cنوش"},
		// 200 two-byte characters is 400 bytes: the limit must count characters.
		{"exactly 200 characters", strings.Repeat("é", 200), strings.Repeat("é", 200)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := Tidy("holder_name", tt.in); err != nil || got != tt.want {
				t.Errorf("Tidy = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestTidyRefuses(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"empty", "", "holder name is required"},
		{"only spaces", "   ", "holder name is required"},
		{"201 characters", strings.Repeat("é", 201), "holder name must be at most 200 characters"},
		{"newline", "Ada\nLovelace", "holder name must not contain control characters"},
		{"tab", "Ada\tLovelace", "holder name must not contain control characters"},
		{"invalid UTF-8", "Ada\xff", "holder name must be valid UTF-8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Tidy("holder_name", tt.in)
			var terr *terrors.Error
			if !errors.As(err, &terr) || terr.Code != "bad_request.holder_name" || terr.Message != tt.want {
				t.Errorf("err = %v, want bad_request.holder_name: %s", err, tt.want)
			}
		})
	}
}

func TestTidyNamesTheFieldItWasGiven(t *testing.T) {
	_, err := Tidy("name", "")
	var terr *terrors.Error
	if !errors.As(err, &terr) || terr.Code != "bad_request.name" || terr.Message != "name is required" {
		t.Errorf("err = %v, want bad_request.name: name is required", err)
	}
}
