package main

import (
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/quick"

	"github.com/miekg/dns"
)

// wordList generates dictionary-style words: no newlines, possibly
// empty entries (which zoneCmd skips).
type wordList []string

func (wordList) Generate(r *rand.Rand, size int) reflect.Value {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	n := r.Intn(8)
	words := make([]string, 0, n)
	for i := 0; i < n; i++ {
		l := r.Intn(12)
		b := make([]byte, l)
		for j := range b {
			b[j] = alphabet[r.Intn(len(alphabet))]
		}
		words = append(words, string(b))
	}
	return reflect.ValueOf(wordList(words))
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	fn := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(fn, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", fn, err)
	}
	return fn
}

// The empty file case is pinned separately in TestLoadWordsEmptyFile.
func TestLoadWordsRoundtrip(t *testing.T) {
	f := func(words wordList) bool {
		if len(words) == 0 {
			return true
		}
		fn := writeTempFile(t, "words.txt", strings.Join(words, "\n"))
		got, err := loadWords(fn)
		if err != nil {
			t.Logf("loadWords(%q): unexpected error %v", fn, err)
			return false
		}
		if !reflect.DeepEqual(got, []string(words)) {
			t.Logf("loadWords roundtrip = %q, want %q", got, []string(words))
			return false
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 300}); err != nil {
		t.Error(err)
	}
}

func TestLoadWordsEmptyFile(t *testing.T) {
	fn := writeTempFile(t, "words.txt", "")
	got, err := loadWords(fn)
	if err != nil {
		t.Fatalf("loadWords: %v", err)
	}
	want := []string{""}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loadWords(empty) = %q, want %q", got, want)
	}
}

func TestLoadWordsTrailingNewline(t *testing.T) {
	fn := writeTempFile(t, "words.txt", "a\nb\n")
	got, err := loadWords(fn)
	if err != nil {
		t.Fatalf("loadWords: %v", err)
	}
	want := []string{"a", "b", ""}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loadWords(\"a\\nb\\n\") = %q, want %q", got, want)
	}
}

func TestLoadWordsMissingFile(t *testing.T) {
	got, err := loadWords(filepath.Join(t.TempDir(), "nonexistent"))
	if err == nil {
		t.Error("loadWords(nonexistent) returned nil error")
	}
	if got != nil {
		t.Errorf("loadWords(nonexistent) = %q, want nil", got)
	}
}

func TestCreateRequestsSequence(t *testing.T) {
	old := workerPool
	defer func() { workerPool = old }()
	workerPool = &WorkerPool{Input: make(chan WorkerInput, 8)}

	createRequests("example.com.")

	want := []WorkerInput{
		{Name: "example.com.", Type: dns.TypeA},
		{Name: "example.com.", Type: dns.TypeAAAA},
		{Name: "example.com.", Type: dns.TypeMX},
		{Name: "example.com.", Type: dns.TypeTXT},
	}
	for i, w := range want {
		got := <-workerPool.Input
		if got != w {
			t.Errorf("request %d = %+v, want %+v", i, got, w)
		}
	}
}
