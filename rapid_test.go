package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	"pgregory.net/rapid"
)

// rapidTempFile creates a per-trial temp file (rapid.T has no
// TempDir/Cleanup in v0.5.3); callers remove it with defer.
func rapidTempFile(t *rapid.T, content string) string {
	f, err := os.CreateTemp("", "dnsmop-rapid-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	return f.Name()
}

var genBoundaryByte = rapid.OneOf(
	rapid.Just(uint8(0x00)),
	rapid.Just(uint8(0xFF)),
	rapid.Just(uint8(0x01)),
	rapid.Just(uint8(0xFE)),
	rapid.Uint8Range(0, 255),
)

// genStructuredIP mixes uniform-random addresses with carry chains,
// the all-ones wrap point, IPv4-mapped addresses, and near-top ranges.
var genStructuredIP = rapid.Custom(func(t *rapid.T) net.IP {
	b := make(net.IP, 16)
	for i := range b {
		b[i] = genBoundaryByte.Draw(t, "byte")
	}
	switch rapid.IntRange(0, 4).Draw(t, "shape") {
	case 0:
		p := rapid.IntRange(0, 15).Draw(t, "pos")
		for i := p + 1; i < 16; i++ {
			b[i] = 0xFF
		}
		b[p] = rapid.SampledFrom([]byte{0x00, 0x01, 0xFE}).Draw(t, "pbyte")
	case 1:
		for i := range b {
			b[i] = 0xFF
		}
	case 2:
		for i := 0; i < 10; i++ {
			b[i] = 0
		}
		b[10], b[11] = 0xFF, 0xFF
	case 3:
		for i := range b {
			b[i] = 0xFF
		}
		n := rapid.IntRange(1, 4).Draw(t, "tail")
		for i := 16 - n; i < 16; i++ {
			b[i] = genBoundaryByte.Draw(t, "tailbyte")
		}
	}
	return b
})

func TestRapidIncrementIPModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ip := genStructuredIP.Draw(t, "ip")
		got := incrementIP(dupIP(ip))
		want := modelIncrementIP(ip)
		if !bytes.Equal(got, want) {
			t.Fatalf("incrementIP(%s) = %s, want %s", ip, got, want)
		}
	})
}

// Increment is a bijection on the 128-bit space: distinct inputs must
// never collide. This law is independent of the reference model.
func TestRapidIncrementIPInjective(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := genStructuredIP.Draw(t, "a")
		b := genStructuredIP.Draw(t, "b")
		if bytes.Equal(a, b) {
			return
		}
		ga := incrementIP(dupIP(a))
		gb := incrementIP(dupIP(b))
		if bytes.Equal(ga, gb) {
			t.Fatalf("collision: incrementIP(%s) == incrementIP(%s) == %s", a, b, ga)
		}
	})
}

// Stateful reuse: one slice is incremented k times in place, as
// subnetCmd does, with observation either at every step or only at
// the suffix (delayed observation).
func TestRapidIncrementIPSequence(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ip := genStructuredIP.Draw(t, "ip")
		k := rapid.IntRange(1, 64).Draw(t, "steps")
		observeEvery := rapid.Bool().Draw(t, "observeEvery")
		got := dupIP(ip)
		want := dupIP(ip)
		for i := 0; i < k; i++ {
			got = incrementIP(got)
			want = modelIncrementIP(want)
			if observeEvery && !bytes.Equal(got, want) {
				t.Fatalf("step %d: got %s, want %s (from %s)", i, got, want, ip)
			}
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("after %d steps: got %s, want %s (from %s)", k, got, want, ip)
		}
	})
}

// Pre(condition): len(a) >= 16. Shorter inputs panic; longer inputs
// must leave the tail beyond byte 15 untouched.
func TestRapidIncrementIPLength(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 20).Draw(t, "len")
		b := make(net.IP, n)
		for i := range b {
			b[i] = genBoundaryByte.Draw(t, "byte")
		}
		if n < 16 {
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				incrementIP(b)
			}()
			if recovered == nil {
				t.Fatalf("incrementIP(len=%d) did not panic, want panic", n)
			}
			return
		}
		got := incrementIP(dupIP(b))
		if !bytes.Equal(got[:16], modelIncrementIP(b[:16])) {
			t.Fatalf("len=%d: got %s, want head %s", n, got, modelIncrementIP(b[:16]))
		}
		if !bytes.Equal(got[16:], b[16:]) {
			t.Fatalf("len=%d: tail bytes modified: %v -> %v", n, b[16:], got[16:])
		}
	})
}

// Random small CIDRs (0-4 host bits), IPv4 and IPv6, including
// near-top ranges that stress the carry into and past the IPv4
// marker; the subnetCmd loop shape must visit exactly the model's
// sequence and terminate.
func TestRapidSubnetIteration(t *testing.T) {
	genCIDR := rapid.Custom(func(t *rapid.T) string {
		hostBits := rapid.IntRange(0, 4).Draw(t, "hostBits")
		if rapid.Bool().Draw(t, "v6") {
			ip := genStructuredIP.Draw(t, "ip")
			if ip.To4() != nil {
				t.Skip("mapped address is not IPv6 input")
			}
			return fmt.Sprintf("%s/%d", ip.String(), 128-hostBits)
		}
		b := rapid.SliceOfN(genBoundaryByte, 4, 4).Draw(t, "v4")
		return fmt.Sprintf("%d.%d.%d.%d/%d", b[0], b[1], b[2], b[3], 32-hostBits)
	})
	rapid.Check(t, func(t *rapid.T) {
		cidr := genCIDR.Draw(t, "cidr")
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("ParseCIDR(%q): %v", cidr, err)
		}
		ip := ipnet.IP.Mask(ipnet.Mask).To16()
		modelIP := dupIP(ip)
		var visited, want []string
		for ; ipnet.Contains(ip); ip = incrementIP(ip) {
			visited = append(visited, ip.String())
			if len(visited) > 20 {
				t.Fatalf("%s: runaway iteration: %v", cidr, visited)
			}
		}
		for ; ipnet.Contains(modelIP); modelIP = modelIncrementIP(modelIP) {
			want = append(want, modelIP.String())
			if len(want) > 20 {
				t.Fatalf("%s: model runaway iteration", cidr)
			}
		}
		if !reflect.DeepEqual(visited, want) {
			t.Fatalf("%s: visited %v, want %v", cidr, visited, want)
		}
	})
}

// Differential: loadServers against an independent bufio.Scanner
// model on raw file content (newlines, CRLF, blanks, tabs, unicode
// spaces, empty fragments).
func TestRapidLoadServersDifferential(t *testing.T) {
	genFrag := rapid.SampledFrom([]string{
		"\n", "\r", "\r\n", " ", "\t", "", ".",
		"1.1.1.1", "8.8.8.8", "dns.example.com", " ", "x",
	})
	rapid.Check(t, func(t *rapid.T) {
		frags := rapid.SliceOfN(genFrag, 0, 12).Draw(t, "frags")
		content := strings.Join(frags, "")
		fn := rapidTempFile(t, content)
		defer os.Remove(fn)
		wp := &WorkerPool{}
		err := wp.loadServers(fn)

		var want []string
		sc := bufio.NewScanner(strings.NewReader(content))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" {
				want = append(want, line)
			}
		}
		if len(want) == 0 {
			if err == nil {
				t.Fatalf("content %q: expected error, got servers %q", content, wp.conf.Servers)
			}
			return
		}
		if err != nil {
			t.Fatalf("content %q: unexpected error %v", content, err)
		}
		if !reflect.DeepEqual(wp.conf.Servers, want) {
			t.Fatalf("content %q: servers %q, want %q", content, wp.conf.Servers, want)
		}
	})
}

func TestRapidLoadWordsRoundtrip(t *testing.T) {
	genWord := rapid.Custom(func(t *rapid.T) string {
		frags := rapid.SliceOfN(rapid.SampledFrom([]string{
			"a", "b", "Z", "0", " ", "\r", ".", "-", "é", " ", "",
		}), 0, 6).Draw(t, "frags")
		return strings.Join(frags, "")
	})
	rapid.Check(t, func(t *rapid.T) {
		words := rapid.SliceOfN(genWord, 0, 6).Draw(t, "words")
		if len(words) == 0 {
			return
		}
		fn := rapidTempFile(t, strings.Join(words, "\n"))
		defer os.Remove(fn)
		got, err := loadWords(fn)
		if err != nil {
			t.Fatalf("loadWords: %v", err)
		}
		if !reflect.DeepEqual(got, words) {
			t.Fatalf("roundtrip: %q -> %q", words, got)
		}
	})
}

// Raw content: element count and join(split(content)) identity are
// computed independently of loadWords' implementation.
func TestRapidLoadWordsRawContent(t *testing.T) {
	genFrag := rapid.SampledFrom([]string{"\n", "\r", "a", "b", "", " ", "é"})
	rapid.Check(t, func(t *rapid.T) {
		frags := rapid.SliceOfN(genFrag, 0, 12).Draw(t, "frags")
		content := strings.Join(frags, "")
		fn := rapidTempFile(t, content)
		defer os.Remove(fn)
		got, err := loadWords(fn)
		if err != nil {
			t.Fatalf("loadWords: %v", err)
		}
		if len(got) != strings.Count(content, "\n")+1 {
			t.Fatalf("content %q: %d elements, want %d", content, len(got), strings.Count(content, "\n")+1)
		}
		if strings.Join(got, "\n") != content {
			t.Fatalf("content %q: join(split) = %q", content, strings.Join(got, "\n"))
		}
	})
}

// Stateful reuse of the global rand source across interleaved lengths.
func TestRapidRandalphaSequence(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 8).Draw(t, "steps")
		for i := 0; i < n; i++ {
			l := rapid.IntRange(0, 32).Draw(t, "len")
			s := randalpha(l)
			if len(s) != l {
				t.Fatalf("step %d: randalpha(%d) produced length %d", i, l, len(s))
			}
			for _, c := range s {
				if !strings.ContainsRune(randalphaAlphabet, c) {
					t.Fatalf("step %d: out-of-alphabet char %q", i, c)
				}
			}
		}
	})
}

// End-to-end zoneCmd against a mock worker pool: request count,
// per-name type coverage, apex, and the 20 numeric variants per word.
// Words are distinct and letters-only so generated names cannot
// collide (variants append digits).
func TestRapidZoneCmdRequests(t *testing.T) {
	genZoneWord := rapid.Custom(func(t *rapid.T) string {
		if rapid.Bool().Draw(t, "empty") {
			return ""
		}
		n := rapid.IntRange(1, 6).Draw(t, "len")
		b := make([]byte, n)
		for i := range b {
			b[i] = rapid.SampledFrom([]byte("abcdefghijklmnopqrstuvwxyz")).Draw(t, "ch")
		}
		return string(b)
	})
	rapid.Check(t, func(t *rapid.T) {
		words := rapid.SliceOfNDistinct(genZoneWord, 0, 4, func(s string) string { return s }).Draw(t, "words")
		const dom = "example.com"
		fn := rapidTempFile(t, strings.Join(words, "\n"))
		defer os.Remove(fn)

		old := workerPool
		defer func() { workerPool = old }()
		wp := &WorkerPool{Input: make(chan WorkerInput, 512), Output: make(chan WorkerOutput, 1)}
		workerPool = wp

		done := make(chan struct{})
		go func() { zoneCmd(dom, fn); close(done) }()
		var got []WorkerInput
		for in := range wp.Input {
			got = append(got, in)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("zoneCmd did not finish")
		}

		nonEmpty := 0
		for _, w := range words {
			if w != "" {
				nonEmpty++
			}
		}
		if len(got) != 4+84*nonEmpty {
			t.Fatalf("words %q: %d requests, want %d", words, len(got), 4+84*nonEmpty)
		}
		validTypes := map[uint16]bool{dns.TypeA: true, dns.TypeAAAA: true, dns.TypeMX: true, dns.TypeTXT: true}
		perName := map[string]map[uint16]int{}
		for _, in := range got {
			if in.Name != dom+"." && !strings.HasSuffix(in.Name, "."+dom+".") {
				t.Fatalf("unexpected name %q", in.Name)
			}
			if !validTypes[in.Type] {
				t.Fatalf("unexpected type %d for %q", in.Type, in.Name)
			}
			m := perName[in.Name]
			if m == nil {
				m = map[uint16]int{}
				perName[in.Name] = m
			}
			m[in.Type]++
		}
		for name, m := range perName {
			if len(m) != 4 {
				t.Fatalf("name %q: types %v, want all 4", name, m)
			}
			for ty, c := range m {
				if c != 1 {
					t.Fatalf("name %q type %d: count %d, want 1", name, ty, c)
				}
			}
		}
		if len(perName[dom+"."]) != 4 {
			t.Fatalf("apex %q missing types: %v", dom+".", perName[dom+"."])
		}
		for _, w := range words {
			if w == "" {
				continue
			}
			if len(perName[w+"."+dom+"."]) != 4 {
				t.Fatalf("word %q base name missing types", w)
			}
			for i := 0; i < 20; i++ {
				nm := w + strconv.Itoa(i) + "." + dom + "."
				if len(perName[nm]) != 4 {
					t.Fatalf("word %q variant %d missing types", w, i)
				}
			}
		}
	})
}

// wildOut is the wire format for mock worker outputs driving
// wildcardCmd in a helper subprocess (os.Exit paths included).
type wildOut struct {
	Rcode *int     `json:"rcode,omitempty"`
	Addrs []string `json:"addrs,omitempty"`
}

// wildcardModel is the specification: claim "wildcard" only after at
// least one consistent A answer; NXDOMAIN or differing addresses mean
// no wildcard; without any A evidence the verdict must not be
// "wildcard".
func wildcardModel(seq []wildOut) string {
	var prev net.IP
	seenA := false
	for _, o := range seq {
		if o.Rcode == nil {
			for _, s := range o.Addrs {
				ip := net.ParseIP(s)
				if prev == nil {
					prev = ip
					seenA = true
					continue
				}
				if !ip.Equal(prev) {
					return "no-wildcard"
				}
			}
		} else if *o.Rcode == dns.RcodeNameError {
			return "no-wildcard"
		}
	}
	if seenA {
		return "wildcard"
	}
	return "no-wildcard"
}

func TestWildcardCmdHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_WILDCARD_HELPER") != "1" {
		return
	}
	data, err := os.ReadFile(os.Getenv("WILDCARD_OUTPUTS"))
	if err != nil {
		os.Exit(2)
	}
	var seq []wildOut
	if err := json.Unmarshal(data, &seq); err != nil {
		os.Exit(2)
	}
	wp := &WorkerPool{
		Input:  make(chan WorkerInput, 1000),
		Output: make(chan WorkerOutput, len(seq)+1),
	}
	for _, o := range seq {
		wo := WorkerOutput{Name: "x.example.com."}
		if o.Rcode != nil {
			wo.Error = &DNSError{Rcode: *o.Rcode}
		} else {
			for _, s := range o.Addrs {
				wo.Answer = append(wo.Answer, &dns.A{A: net.ParseIP(s)})
			}
		}
		wp.Output <- wo
	}
	var inputWg sync.WaitGroup
	if fn := os.Getenv("WILDCARD_INPUTS"); fn != "" {
		f, err := os.Create(fn)
		if err != nil {
			os.Exit(2)
		}
		inputWg.Add(1)
		go func() {
			defer inputWg.Done()
			defer f.Close()
			enc := json.NewEncoder(f)
			for in := range wp.Input {
				enc.Encode(in)
			}
		}()
	}
	workerPool = wp
	wildcardCmd("example.com")
	inputWg.Wait()
	os.Exit(0)
}

func runWildcardHelper(t *rapid.T, seq []wildOut) (string, string, []WorkerInput) {
	data, err := json.Marshal(seq)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	fn := rapidTempFile(t, string(data))
	defer os.Remove(fn)
	inFn := rapidTempFile(t, "")
	defer os.Remove(inFn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestWildcardCmdHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_WILDCARD_HELPER=1", "WILDCARD_OUTPUTS="+fn, "WILDCARD_INPUTS="+inFn)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err = cmd.Run()
	verdict := "harness-error"
	if err == nil {
		verdict = "wildcard"
	} else if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
		verdict = "no-wildcard"
	}
	var inputs []WorkerInput
	if verdict == "wildcard" {
		f, ferr := os.Open(inFn)
		if ferr != nil {
			t.Fatalf("open inputs: %v", ferr)
		}
		defer f.Close()
		dec := json.NewDecoder(f)
		for {
			var in WorkerInput
			if derr := dec.Decode(&in); derr == io.EOF {
				break
			} else if derr != nil {
				t.Fatalf("decode input: %v", derr)
			}
			inputs = append(inputs, in)
		}
	}
	return verdict, buf.String(), inputs
}

// Differential: wildcardCmd's verdict against wildcardModel over
// random response sequences (successes with 0-2 A answers, NXDOMAIN,
// other errors), executed in a subprocess because noWildcard exits.
func TestRapidWildcardCmdDifferential(t *testing.T) {
	genAddr := rapid.SampledFrom([]string{"1.2.3.4", "1.2.3.4", "5.6.7.8", "9.9.9.9"})
	genOut := rapid.Custom(func(t *rapid.T) wildOut {
		switch rapid.IntRange(0, 3).Draw(t, "kind") {
		case 0:
			addrs := rapid.SliceOfN(genAddr, 0, 2).Draw(t, "addrs")
			return wildOut{Addrs: addrs}
		case 1:
			return wildOut{Addrs: []string{genAddr.Draw(t, "addr")}}
		case 2:
			rc := dns.RcodeNameError
			return wildOut{Rcode: &rc}
		default:
			rc := rapid.SampledFrom([]int{dns.RcodeServerFailure, dns.RcodeRefused}).Draw(t, "rcode")
			return wildOut{Rcode: &rc}
		}
	})
	rapid.Check(t, func(t *rapid.T) {
		seq := rapid.SliceOfN(genOut, 0, 6).Draw(t, "seq")
		want := wildcardModel(seq)
		got, output, inputs := runWildcardHelper(t, seq)
		if got == "harness-error" {
			t.Fatalf("helper failed: %s", output)
		}
		if got != want {
			t.Fatalf("seq %+v: verdict %q, want %q (output: %s)", seq, got, want, output)
		}
		if got == "wildcard" {
			if len(inputs) != 100 {
				t.Fatalf("seq %+v: %d requests, want 100", seq, len(inputs))
			}
			for _, in := range inputs {
				if in.Type != dns.TypeA {
					t.Fatalf("request type %d, want A", in.Type)
				}
				label := strings.TrimSuffix(in.Name, ".example.com.")
				if label == in.Name || len(label) != 5 {
					t.Fatalf("bad query name %q", in.Name)
				}
				for _, c := range label {
					if !strings.ContainsRune(randalphaAlphabet, c) {
						t.Fatalf("query name %q: out-of-alphabet char %q", in.Name, c)
					}
				}
			}
		}
	})
}
