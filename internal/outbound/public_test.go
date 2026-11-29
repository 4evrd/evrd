package outbound

import (
	"context"
	"net/netip"
	"testing"
)

// A public-only connection drops the private addresses a name resolves
// to, and fails when none are left; others are left alone.
func TestKeepPublic(t *testing.T) {
	addrs := []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("::1")}
	got, err := keepPublic(context.Background(), "h", addrs)
	if err != nil || len(got) != 3 {
		t.Fatalf("not public-only: %v %v", got, err)
	}
	ctx := PublicOnly(context.Background())
	got, err = keepPublic(ctx, "h", addrs)
	if err != nil || len(got) != 1 || got[0].String() != "8.8.8.8" {
		t.Fatalf("public-only: %v %v", got, err)
	}
	if _, err := keepPublic(ctx, "rebound.example", addrs[:1]); err == nil {
		t.Fatal("a name resolving only to a private address got through")
	}
}

// Dial checks the resolved addresses, so a name pointing somewhere
// private is refused before anything connects.
func TestDialPublicOnly(t *testing.T) {
	d, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	d.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	if _, err := d.Dial(PublicOnly(context.Background()), 1, "sneaky.example", 6667); err == nil {
		t.Fatal("dialled a loopback address")
	}
	if _, err := d.DialFrom(PublicOnly(context.Background()), 1, "127.0.0.1", "sneaky.example", 6667); err == nil {
		t.Fatal("dialled a loopback address from a bind host")
	}
}
