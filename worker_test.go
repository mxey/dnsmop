package main

import (
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// startTestDNSServer runs a loopback-only UDP DNS server on an
// ephemeral port; nothing leaves the host.
func startTestDNSServer(t *testing.T, handler dns.Handler) (port string, stop func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	srv := &dns.Server{PacketConn: pc, Handler: handler}
	go srv.ActivateAndServe()
	return strconv.Itoa(pc.LocalAddr().(*net.UDPAddr).Port), func() { srv.Shutdown() }
}

func testDNSHandler(w dns.ResponseWriter, r *dns.Msg) {
	q := r.Question[0]
	m := new(dns.Msg)
	if q.Name == "nx.example.com." {
		m.SetRcode(r, dns.RcodeNameError)
	} else {
		m.SetReply(r)
		if q.Qtype == dns.TypeA {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.ParseIP("1.2.3.4"),
			})
		}
	}
	w.WriteMsg(m)
}

func newTestPool(workers int, servers []string, port string, attempts, timeout int) *WorkerPool {
	wp := &WorkerPool{
		Input:  make(chan WorkerInput, 128),
		Output: make(chan WorkerOutput, 128),
		conf: &dns.ClientConfig{
			Servers:  servers,
			Port:     port,
			Attempts: attempts,
			Timeout:  timeout,
			Ndots:    1,
		},
	}
	for i := 0; i < workers; i++ {
		wp.wg.Add(1)
		go wp.worker()
	}
	return wp
}

func closedUDPPort(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	port := strconv.Itoa(pc.LocalAddr().(*net.UDPAddr).Port)
	pc.Close()
	return port
}

func recvOutput(t *testing.T, wp *WorkerPool, d time.Duration) WorkerOutput {
	t.Helper()
	select {
	case out := <-wp.Output:
		return out
	case <-time.After(d):
		t.Fatal("timed out waiting for worker output")
		return WorkerOutput{}
	}
}

func TestWorkerSuccessAndRcodeMapping(t *testing.T) {
	port, stop := startTestDNSServer(t, dns.HandlerFunc(testDNSHandler))
	defer stop()
	wp := newTestPool(2, []string{"127.0.0.1"}, port, 2, 1)
	defer wp.Shutdown()

	wp.Input <- WorkerInput{Name: "example.com.", Type: dns.TypeA}
	out := recvOutput(t, wp, 5*time.Second)
	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Name != "example.com." {
		t.Errorf("Name = %q, want %q", out.Name, "example.com.")
	}
	if len(out.Answer) != 1 {
		t.Fatalf("len(Answer) = %d, want 1", len(out.Answer))
	}
	a, ok := out.Answer[0].(*dns.A)
	if !ok || !a.A.Equal(net.ParseIP("1.2.3.4")) {
		t.Errorf("Answer[0] = %v, want A 1.2.3.4", out.Answer[0])
	}

	wp.Input <- WorkerInput{Name: "nx.example.com.", Type: dns.TypeA}
	out = recvOutput(t, wp, 5*time.Second)
	derr, ok := out.Error.(*DNSError)
	if !ok {
		t.Fatalf("Error = %v (%T), want *DNSError", out.Error, out.Error)
	}
	if derr.Rcode != dns.RcodeNameError {
		t.Errorf("Rcode = %d, want NXDOMAIN (%d)", derr.Rcode, dns.RcodeNameError)
	}
	if derr.Error() != "NXDOMAIN" {
		t.Errorf("Error() = %q, want %q", derr.Error(), "NXDOMAIN")
	}
}

// Liveness: on persistent transport errors the worker must give up
// after conf.Attempts and emit an error output, not retry forever.
func TestWorkerDeadServerLiveness(t *testing.T) {
	wp := newTestPool(1, []string{"127.0.0.1"}, closedUDPPort(t), 2, 1)
	wp.Input <- WorkerInput{Name: "example.com.", Type: dns.TypeA}

	select {
	case out := <-wp.Output:
		if out.Error == nil {
			t.Fatalf("expected error output, got %+v", out)
		}
		if out.Name != "example.com." {
			t.Errorf("Name = %q, want %q", out.Name, "example.com.")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no output within 5s: worker retries transport errors forever, ignoring conf.Attempts")
	}

	done := make(chan struct{})
	go func() { wp.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung after dead-server query")
	}
}

// Robustness: an empty server list must yield an error output, not a
// rand.Intn(0) panic in the worker goroutine.
func TestWorkerNoServers(t *testing.T) {
	wp := newTestPool(1, nil, "53", 2, 1)
	defer wp.Shutdown()
	wp.Input <- WorkerInput{Name: "example.com.", Type: dns.TypeA}
	out := recvOutput(t, wp, 5*time.Second)
	if out.Error == nil {
		t.Fatal("expected error output for empty server list")
	}
}

func TestWorkerShutdown(t *testing.T) {
	port, stop := startTestDNSServer(t, dns.HandlerFunc(testDNSHandler))
	defer stop()
	wp := newTestPool(3, []string{"127.0.0.1"}, port, 2, 1)

	done := make(chan struct{})
	go func() { wp.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung with idle workers")
	}
	if _, ok := <-wp.Output; ok {
		t.Fatal("Output not closed after Shutdown")
	}
}

func TestWorkerConcurrent(t *testing.T) {
	port, stop := startTestDNSServer(t, dns.HandlerFunc(testDNSHandler))
	defer stop()
	wp := newTestPool(4, []string{"127.0.0.1"}, port, 2, 2)

	const n = 50
	for i := 0; i < n; i++ {
		wp.Input <- WorkerInput{Name: fmt.Sprintf("h%d.example.com.", i), Type: dns.TypeA}
	}
	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		out := recvOutput(t, wp, 10*time.Second)
		if out.Error != nil {
			t.Fatalf("query %d: unexpected error %v", i, out.Error)
		}
		if len(out.Answer) != 1 {
			t.Fatalf("query %d: %d answers, want 1", i, len(out.Answer))
		}
		seen[out.Name] = true
	}
	if len(seen) != n {
		t.Errorf("got %d distinct response names, want %d", len(seen), n)
	}
	wp.Shutdown()
}
