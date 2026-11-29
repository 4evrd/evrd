package client

import (
	"context"
	"encoding/base64"
	"net"
	"strings"
	"testing"

	"github.com/4evrd/evrd/internal/config"
	"github.com/4evrd/evrd/internal/managed"
	"github.com/4evrd/evrd/internal/outbound"
	"github.com/4evrd/evrd/internal/testirc"
)

// userNetworksRig is the managed rig with managed_user_networks set to
// max, and a second IRC server for the users' own networks.
func userNetworksRig(t *testing.T, max int) (*managedRig, *testirc.Log, string, string) {
	t.Helper()
	r := newManagedRig(t)
	c := config.Default()
	c.Managed = r.mode.Config()
	c.Managed.UserNetworks = max
	m := managed.New(c)
	m.SetTokens(r.mode.Tokens())
	r.mode = m
	r.srv.SetManaged(m)
	r.prov = &managed.Provisioner{Mode: m, Accounts: r.acc, Bouncer: r.b, Store: r.st}
	old := publicHost
	publicHost = func(h string) bool { return h == "127.0.0.1" || old(h) } // the test servers
	t.Cleanup(func() { publicHost = old })
	other := &testirc.Log{}
	host, port, _ := net.SplitHostPort(testirc.StartLogged(t, other))
	return r, other, host, port
}

// bearerTo signs in with OAUTHBEARER naming network ("/network", the
// token's account) and caps.
func (r *managedRig) bearerTo(network, token string, caps ...string) *recClient {
	rc := r.dial()
	rc.send("CAP LS 302")
	rc.send("NICK alice")
	rc.send("USER alice 0 * :Alice")
	rc.send("CAP REQ :" + strings.Join(append([]string{"sasl"}, caps...), " "))
	rc.send("AUTHENTICATE OAUTHBEARER")
	rc.expect("AUTHENTICATE +")
	authz := ""
	if network != "" {
		authz = "a=/" + network
	}
	rc.send("AUTHENTICATE " + base64.StdEncoding.EncodeToString([]byte("n,"+authz+",\x01auth=Bearer "+token+"\x01\x01")))
	rc.expect("903")
	rc.send("CAP END")
	return rc
}

// managed_user_networks: a signed-in account adds a network of its own
// with soju.im/bouncer-networks and attaches to it by name; that
// connection gets no WEBIRC; the managed network can't be changed or
// removed; the limit holds; a client naming no network still gets the
// managed one; and still nothing names evrd.
func TestManagedUserNetworks(t *testing.T) {
	r, other, host, port := userNetworksRig(t, 1)
	r.put("alice", managed.UserInput{Subject: new("usr_alice"), Channels: &[]string{"#chat"}})
	tok := r.issuer.Token("usr_alice", "alice")

	// the bouncer connection: bound to none, it sees the managed network
	bc := r.bearerTo("", tok, "batch", "soju.im/bouncer-networks", "soju.im/bouncer-networks-notify")
	bc.expect(" 001 alice ")
	bc.send("BOUNCER LISTNETWORKS")
	home := bc.expect("BOUNCER NETWORK ")
	if !strings.Contains(home, "name=ExampleNet") {
		t.Fatalf("networks: %q", home)
	}
	homeID := ""
	f := strings.Fields(home)
	for i, w := range f {
		if w == "NETWORK" {
			homeID = f[i+1]
		}
	}

	// the managed network stays as it is
	bc.send("BOUNCER DELNETWORK " + homeID)
	bc.expect("FAIL BOUNCER UNKNOWN_ERROR DELNETWORK " + homeID + " :This network can't be changed")
	bc.send("BOUNCER CHANGENETWORK " + homeID + " host=elsewhere.example")
	bc.expect("FAIL BOUNCER UNKNOWN_ERROR CHANGENETWORK " + homeID)
	bc.send("BOUNCER ADDNETWORK name=ExampleNet;host=" + host + ";port=" + port + ";tls=0")
	bc.expect("FAIL BOUNCER INVALID_ATTRIBUTE ADDNETWORK")

	// private addresses and local names are refused
	for _, h := range []string{"10.0.0.5", "localhost", "auth", "postgres.internal", "[::1]", "169.254.169.254"} {
		bc.send("BOUNCER ADDNETWORK name=Bad;host=" + h + ";port=6667;tls=0")
		bc.expect("FAIL BOUNCER INVALID_ATTRIBUTE ADDNETWORK * host")
	}

	// a network of alice's own
	bc.send("BOUNCER ADDNETWORK name=Other;host=" + host + ";port=" + port + ";tls=0")
	bc.expect("BOUNCER ADDNETWORK ")
	eventually(t, "the connection to the user's network", func() bool { return other.Has("NICK alice") })
	for _, l := range other.Lines() {
		if strings.HasPrefix(l, "WEBIRC") {
			t.Errorf("a user network was sent %q", l)
		}
	}

	// the limit: one of her own
	bc.send("BOUNCER ADDNETWORK name=Third;host=" + host + ";port=" + port + ";tls=0")
	bc.expect("FAIL BOUNCER UNKNOWN_ERROR ADDNETWORK * :You can have 1 networks of your own")

	// attach to it by name, with the token
	oc := r.bearerTo("Other", tok, "message-tags")
	oc.expect(":irc.example.org 001 alice :Welcome to the Other IRC Network alice")
	oc.expect("This server is part of Other")
	oc.send("JOIN #elsewhere")
	eventually(t, "the JOIN on the user's network", func() bool { return other.Has("JOIN #elsewhere") })
	if r.irc.Has("JOIN #elsewhere") {
		t.Error("the JOIN went to the managed network")
	}

	// or with the token as the server password
	pc := r.dial()
	pc.send("PASS /Other:" + tok)
	pc.send("NICK alice")
	pc.send("USER alice 0 * :x")
	pc.expect("Welcome to the Other IRC Network alice")
	pc.c.Close() // the client limit is 3
	eventually(t, "the client gone", func() bool { return len(r.b.ClientsByUser()) == 0 || r.b.ClientsByUser()[mustUser(t, r, "alice")] < 3 })

	// a client naming no network, without bouncer-networks: the managed one
	hc := r.bearer("OAUTHBEARER", tok)
	hc.expect("903")
	hc.send("CAP END")
	hc.expect("Welcome to the ExampleNet IRC Network alice")
	hc.expect("JOIN #chat")

	// the managed network keeps its WEBIRC
	if !r.irc.Has("WEBIRC webirc-secret boson 127.0.0.1 127.0.0.1") {
		t.Error("no WEBIRC on the managed network")
	}

	nets, _ := r.acc.ListNetworks(context.Background(), mustUser(t, r, "alice"))
	if len(nets) != 2 {
		t.Fatalf("networks %+v", nets)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.seen {
		if strings.Contains(strings.ToLower(l), "evrd") || strings.Contains(l, "*status!") {
			t.Errorf("a client was sent %q", l)
		}
	}
}

// Off (the default), BOUNCER stays unknown and "/network" is ignored: the
// managed network it is.
func TestManagedUserNetworksOff(t *testing.T) {
	r := newManagedRig(t)
	r.put("alice", managed.UserInput{Subject: new("usr_alice"), Channels: &[]string{"#chat"}})
	tok := r.issuer.Token("usr_alice", "alice")
	c := r.bearerTo("Other", tok)
	c.expect("Welcome to the ExampleNet IRC Network alice")
	c.send("BOUNCER LISTNETWORKS")
	c.expect("421 alice BOUNCER :Unknown command")
}

// Guests have their session and nothing more.
func TestManagedUserNetworksNotForGuests(t *testing.T) {
	r, _ := guestRig(t)
	c := config.Default()
	c.Managed = r.mode.Config()
	c.Managed.UserNetworks, c.Managed.Guests = 3, true
	m := managed.New(c)
	m.SetTokens(r.mode.Tokens())
	r.mode = m
	r.srv.SetManaged(m)
	g := &managed.Guests{Mode: m, Accounts: r.acc, Bouncer: r.b, Log: r.srv.log}
	r.srv.SetGuests(g)

	gc := r.dial()
	gc.send("CAP LS 302")
	gc.send("NICK visitor")
	gc.send("USER web 0 * :A visitor")
	gc.send("CAP REQ :batch soju.im/bouncer-networks")
	gc.send("CAP END")
	gc.expect("Welcome to the ExampleNet IRC Network visitor")
	gc.send("BOUNCER ADDNETWORK host=irc.libera.chat")
	gc.expect("FAIL BOUNCER ACCOUNT_REQUIRED ADDNETWORK :Sign in to add networks")
}

func mustUser(t *testing.T, r *managedRig, name string) int64 {
	t.Helper()
	u, err := r.acc.UserByUsername(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestPublicHost(t *testing.T) {
	for h, want := range map[string]bool{
		"irc.libera.chat": true, "1.1.1.1": true, "2a01:4f8::1": true,
		"127.0.0.1": false, "10.1.2.3": false, "192.168.1.5": false, "172.20.0.4": false, "100.64.0.1": false,
		"[::1]": false, "fd00::1": false, "fe80::1": false, "169.254.169.254": false,
		"localhost": false, "postgres": false, "x.local": false, "db.internal": false, "": false,
	} {
		if got := outbound.PublicHost(h); got != want {
			t.Errorf("PublicHost(%q) = %v", h, got)
		}
	}
}
