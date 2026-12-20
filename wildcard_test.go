package main

import (
	"strings"
	"testing"
	"testing/quick"
)

const randalphaAlphabet = "ABCDEFJKLMNOPQRSTUVWXYZ"

func TestRandalphaLengthAndCharset(t *testing.T) {
	f := func(l uint8) bool {
		n := int(l)
		s := randalpha(n)
		if len(s) != n {
			t.Logf("randalpha(%d) produced length %d", n, len(s))
			return false
		}
		for _, c := range s {
			if !strings.ContainsRune(randalphaAlphabet, c) {
				t.Logf("randalpha(%d) produced out-of-alphabet char %q", n, c)
				return false
			}
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
}

func TestRandalphaZero(t *testing.T) {
	if s := randalpha(0); s != "" {
		t.Errorf("randalpha(0) = %q, want \"\"", s)
	}
}

// Pre(condition): length must be non-negative; make([]byte, l) panics
// otherwise. This pins that contract.
func TestRandalphaNegativePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("randalpha(-1) did not panic, want panic")
		}
	}()
	randalpha(-1)
}
