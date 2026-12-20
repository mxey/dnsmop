package main

import (
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/quick"

	"github.com/miekg/dns"
)

// serverList generates realistic server entries (IPv4 addresses and
// hostnames): non-empty, no newlines, no surrounding whitespace.
type serverList []string

func (serverList) Generate(r *rand.Rand, size int) reflect.Value {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz.-"
	n := r.Intn(5)
	servers := make([]string, 0, n)
	for i := 0; i < n; i++ {
		l := 1 + r.Intn(15)
		b := make([]byte, l)
		for j := range b {
			b[j] = alphabet[r.Intn(len(alphabet))]
		}
		servers = append(servers, string(b))
	}
	return reflect.ValueOf(serverList(servers))
}

// Files are written with one server per line and a trailing newline,
// the common case.
func TestLoadServersRoundtrip(t *testing.T) {
	f := func(servers serverList) bool {
		if len(servers) == 0 {
			return true
		}
		fn := writeTempFile(t, "servers.conf", strings.Join(servers, "\n")+"\n")
		wp := &WorkerPool{}
		if err := wp.loadServers(fn); err != nil {
			t.Logf("loadServers(%q): unexpected error %v", fn, err)
			return false
		}
		if !reflect.DeepEqual(wp.conf.Servers, []string(servers)) {
			t.Logf("loadServers servers = %q, want %q", wp.conf.Servers, []string(servers))
			return false
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 300}); err != nil {
		t.Error(err)
	}
}

func TestLoadServersCRLF(t *testing.T) {
	fn := writeTempFile(t, "servers.conf", "1.1.1.1\r\n8.8.8.8\r\n")
	wp := &WorkerPool{}
	if err := wp.loadServers(fn); err != nil {
		t.Fatalf("loadServers: %v", err)
	}
	want := []string{"1.1.1.1", "8.8.8.8"}
	if !reflect.DeepEqual(wp.conf.Servers, want) {
		t.Errorf("loadServers(CRLF) servers = %q, want %q", wp.conf.Servers, want)
	}
}

func TestLoadServersEmptyFile(t *testing.T) {
	fn := writeTempFile(t, "servers.conf", "")
	wp := &WorkerPool{}
	if err := wp.loadServers(fn); err == nil {
		t.Errorf("loadServers(empty) servers = %q, want error", wp.conf.Servers)
	}
}

func TestLoadServersMissingFile(t *testing.T) {
	wp := &WorkerPool{}
	if err := wp.loadServers(filepath.Join(t.TempDir(), "nonexistent")); err == nil {
		t.Error("loadServers(nonexistent) returned nil error")
	}
}

func TestDNSErrorString(t *testing.T) {
	for rcode, name := range dns.RcodeToString {
		e := &DNSError{Rcode: rcode}
		if e.Error() != name {
			t.Errorf("DNSError{%d}.Error() = %q, want %q", rcode, e.Error(), name)
		}
	}
	// Unknown rcodes miss the map and yield an empty message; pinned.
	if e := (&DNSError{Rcode: 999}).Error(); e != "" {
		t.Errorf("DNSError{999}.Error() = %q, want \"\"", e)
	}
}
