package csi //nolint:testpackage // it tests internal helpers

import (
	"context"
	"testing"
)

func TestNormalizeAddress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "empty", in: "", want: "", ok: false},
		{name: "ipv4", in: "10.0.0.1", want: "10.0.0.1", ok: true},
		{name: "ipv6", in: "2001:db8::1", want: "2001:db8::1", ok: true},
		{name: "ipv4_cidr", in: "10.0.0.1/24", want: "10.0.0.1/24", ok: true},
		{name: "ipv6_cidr", in: "2001:db8::/64", want: "2001:db8::/64", ok: true},
		{name: "invalid_ip", in: "10.0.0.999", want: "", ok: false},
		{name: "invalid_cidr", in: "10.0.0.1/33", want: "", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := normalizeAddress(ctx, "test-node", tt.in)
			if ok != tt.ok {
				t.Fatalf("normalizeAddress(%q) ok=%v, want %v", tt.in, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("normalizeAddress(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeNodeAddressList(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "empty", in: "", want: "", ok: false},
		{name: "spaces_only", in: "  ", want: "", ok: false},
		{name: "single_ipv4", in: ",, 10.0.0.1 , ,", want: "10.0.0.1", ok: true},
		{name: "trim_and_cidr", in: " 10.0.0.1/24 , 192.168.0.2/32 ", want: "10.0.0.1/24,192.168.0.2/32", ok: true},
		{name: "skip_invalid", in: "bad,10.0.0.1", want: "10.0.0.1", ok: true},
		{name: "all_invalid", in: "bad", want: "", ok: true},
		{name: "empty_element", in: "10.0.0.1, ,10.0.0.2", want: "10.0.0.1,10.0.0.2", ok: true},
		{name: "ipv6", in: "2001:db8::1,2001:db8::/64", want: "2001:db8::1,2001:db8::/64", ok: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := normalizeNodeAddressList(ctx, "test-node", tt.in)
			if ok != tt.ok {
				t.Fatalf("normalizeNodeAddressList(%q) ok=%v, want %v", tt.in, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("normalizeNodeAddressList(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
