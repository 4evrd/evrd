package client

import (
	"strings"
	"testing"
	"time"
)

// mIRC's /hop parts the channel and joins it straight back, both lines at
// once: the client is back in, with every member in its nicklist (#175).
func TestHop(t *testing.T) {
	type tc struct {
		name     string
		quiet    bool
		netCaps  string
		caps     []string
		second   bool // another client (the web app) is attached too
		dropped  bool // the link dropped and came back first
		reattach bool // the client reconnected to evrd first
	}
	netCaps := "batch labeled-response echo-message multi-prefix userhost-in-names extended-join message-tags server-time account-notify away-notify chghost"
	for _, c := range []tc{
		{name: "plain", quiet: true},
		{name: "mirc caps", quiet: true, caps: mircCaps},
		{name: "mirc caps, ircv3 network", quiet: true, netCaps: netCaps, caps: mircCaps},
		{name: "second client", quiet: true, netCaps: netCaps, caps: mircCaps, second: true},
		{name: "after a drop", quiet: true, netCaps: netCaps, caps: mircCaps, dropped: true},
		{name: "after a drop, kick on drop", quiet: false, netCaps: netCaps, caps: mircCaps, dropped: true},
		{name: "after a reattach", quiet: true, netCaps: netCaps, caps: mircCaps, reattach: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRigCaps(t, c.netCaps)
			u := r.user
			u.QuietRejoin = c.quiet
			r.st.UpdateUser(r.ctx, u)
			ic := r.attached(c.caps...)
			if c.second {
				r.attached("message-tags", "echo-message", "server-time", "batch", "extended-join", "away-notify")
			}
			ic.quiet(time.Second)
			if c.dropped {
				r.irc.Drop()
				if !c.quiet {
					ic.until(" KICK #one alice_one ")
					ic.send("JOIN #one")
				}
				ic.quiet(3 * time.Second)
			}
			if c.reattach {
				ic.c.Close()
				ic = r.attach("alice/one:alice-password", c.caps...)
				ic.quiet(2 * time.Second)
			}

			for i := 0; i < 3; i++ {
				ic.send("PART #one\r\nJOIN #one") // /hop: one write
				seen := ic.untilWithin(" 366 alice_one #one ", 5*time.Second)
				list, open := nicklist(seen, "#one", "alice_one")
				if !open || !list["alice_one"] || !list["op"] {
					t.Fatalf("hop %d: open %v, nicklist %v:\n%s", i+1, open, list, strings.Join(seen, "\n"))
				}
			}
		})
	}
}

// /hop while evrd's link is down: once it's back, the client is in the
// channel with everyone in its nicklist (#175). (Down as far as evrd knows:
// what's written to a link that died before evrd noticed is lost with it.)
func TestHopWhileDown(t *testing.T) {
	for _, quiet := range []bool{true, false} {
		t.Run(map[bool]string{true: "quiet rejoin", false: "kick on drop"}[quiet], func(t *testing.T) {
			r := newRig(t)
			u := r.user
			u.QuietRejoin = quiet
			r.st.UpdateUser(r.ctx, u)
			ic := r.attached(mircCaps...)
			seen := ic.quiet(time.Second)
			r.irc.Drop()
			if quiet {
				seen = append(seen, ic.until("NOTICE #one :Disconnected")...)
			} else {
				seen = append(seen, ic.until(" KICK #one alice_one ")...)
			}
			ic.send("PART #one\r\nJOIN #one")
			defer func() {
				if t.Failed() {
					t.Logf("the network got:\n%s\nevrd logged:\n%s", strings.Join(r.irc.Lines(), "\n"), r.logs.String())
				}
			}()
			seen = append(seen, ic.untilWithin(" 366 alice_one #one ", 10*time.Second)...)
			list, open := nicklist(seen, "#one", "alice_one")
			if !open || !list["alice_one"] || !list["op"] {
				t.Fatalf("open %v, nicklist %v:\n%s", open, list, strings.Join(seen, "\n"))
			}
		})
	}
}

// untilWithin is until with its own deadline: for a reply that waits on
// evrd reconnecting.
func (ic *ircClient) untilWithin(want string, d time.Duration) []string {
	ic.t.Helper()
	ic.c.SetReadDeadline(time.Now().Add(d))
	var seen []string
	for ic.sc.Scan() {
		l := ic.sc.Text()
		if p, ok := strings.CutPrefix(l, "PING "); ok {
			ic.send("PONG " + p)
			continue
		}
		seen = append(seen, l)
		if strings.Contains(l, want) {
			return seen
		}
	}
	ic.t.Fatalf("never got %q; saw:\n%s", want, strings.Join(seen, "\n"))
	return nil
}
