package main

import (
	"bytes"
	"math/big"
	"math/rand"
	"net"
	"reflect"
	"testing"
	"testing/quick"
)

// modelIncrementIP is the brute-force reference: interpret the 16-byte
// big-endian address as an unsigned 128-bit integer and return
// (n + 1) mod 2^128 in the same encoding.
func modelIncrementIP(a net.IP) net.IP {
	n := new(big.Int).SetBytes(a)
	n.Add(n, big.NewInt(1))
	m := new(big.Int).Lsh(big.NewInt(1), 128)
	n.Mod(n, m)
	out := n.Bytes()
	res := make(net.IP, 16)
	copy(res[16-len(out):], out)
	return res
}

func dupIP(a net.IP) net.IP {
	b := make(net.IP, len(a))
	copy(b, a)
	return b
}

// ip16 wraps net.IP with a generator biased toward 0x00/0xFF bytes so
// carry chains across byte boundaries occur frequently.
type ip16 net.IP

func (ip16) Generate(r *rand.Rand, size int) reflect.Value {
	alphabet := []byte{0x00, 0x00, 0xFF, 0xFF, 0x01, 0xFE, 0x7F, 0x80}
	b := make(net.IP, 16)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return reflect.ValueOf(ip16(b))
}

func TestIncrementIPMatchesModel(t *testing.T) {
	f := func(a ip16) bool {
		ip := net.IP(a)
		got := incrementIP(dupIP(ip))
		want := modelIncrementIP(ip)
		if len(got) != 16 {
			t.Logf("incrementIP(%s) returned length %d, want 16", ip, len(got))
			return false
		}
		if !bytes.Equal(got, want) {
			t.Logf("incrementIP(%s) = %s, want %s", ip, got, want)
			return false
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 2000}); err != nil {
		t.Error(err)
	}
}

// TestIncrementIPBoundaryGrid enumerates 100% of the structured carry
// cutoffs: every byte position paired with trailing 0xFF chains, the
// all-ones wrap point, and single-byte values.
func TestIncrementIPBoundaryGrid(t *testing.T) {
	zero := make(net.IP, 16)
	ones := make(net.IP, 16)
	for i := range ones {
		ones[i] = 0xFF
	}
	cases := []net.IP{zero, ones}
	for p := 0; p < 16; p++ {
		chain := make(net.IP, 16)
		for i := p + 1; i < 16; i++ {
			chain[i] = 0xFF
		}
		cases = append(cases, chain)

		fe := dupIP(chain)
		fe[p] = 0xFE
		cases = append(cases, fe)

		hole := dupIP(ones)
		hole[p] = 0x00
		cases = append(cases, hole)

		for _, v := range []byte{0x01, 0x7F, 0xFE, 0xFF} {
			single := make(net.IP, 16)
			single[p] = v
			cases = append(cases, single)
		}
	}
	for _, tc := range cases {
		got := incrementIP(dupIP(tc))
		want := modelIncrementIP(tc)
		if !bytes.Equal(got, want) {
			t.Errorf("incrementIP(%s) = %s, want %s", tc, got, want)
		}
	}
}

// TestSubnetIterationMatchesModel drives the same loop shape as
// subnetCmd (without network I/O) and checks the visited sequence
// against the reference model, including termination.
func TestSubnetIterationMatchesModel(t *testing.T) {
	for _, cidr := range []string{
		"192.168.0.0/30",
		"10.0.0.0/29",
		"2001:db8::/126",
		"2001:db8::ff/128",
	} {
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("ParseCIDR(%q): %v", cidr, err)
		}
		ip := ipnet.IP.Mask(ipnet.Mask).To16()
		modelIP := dupIP(ip)
		var visited, want []string
		for ; ipnet.Contains(ip); ip = incrementIP(ip) {
			visited = append(visited, ip.String())
			if len(visited) > 16 {
				t.Fatalf("%s: runaway iteration, visited %v", cidr, visited)
			}
		}
		for ; ipnet.Contains(modelIP); modelIP = modelIncrementIP(modelIP) {
			want = append(want, modelIP.String())
			if len(want) > 16 {
				t.Fatalf("%s: model runaway iteration", cidr)
			}
		}
		if !reflect.DeepEqual(visited, want) {
			t.Errorf("%s: visited %v, want %v", cidr, visited, want)
		}
	}
}
