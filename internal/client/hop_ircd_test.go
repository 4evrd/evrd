package client

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// Against real IRC servers (EVRD_E2E_IRCDS="name=host:port,…",
// dev/e2e-ircds.sh): mIRC through evrd hops a channel someone else is in,
// again and again, and is back in it each time with both of them in its
// nicklist (#175).
func TestHopRealServers(t *testing.T) {
	list := os.Getenv("EVRD_E2E_IRCDS")
	if list == "" {
		t.Skip(`set EVRD_E2E_IRCDS="name=host:port,…" (dev/e2e-ircds.sh)`)
	}
	for _, s := range strings.Split(list, ",") {
		name, server, _ := strings.Cut(strings.TrimSpace(s), "=")
		t.Run(name, func(t *testing.T) {
			classic := fmt.Sprintf("cl%04d", time.Now().UnixNano()%10000) // within ngircd's 9
			direct(t, server, classic, "#one")

			r := newRigAt(t, "", server)
			ic := r.attach("alice/one:alice-password", mircCaps...)
			ic.untilWithin(" 366 alice_one #one ", 90*time.Second)
			for i := 1; i <= 10; i++ {
				ic.send("PART #one\r\nJOIN #one")
				// the names' end, not a set time: a server slows a client
				// that hops quickly, and each hop waits for the last
				seen := ic.untilWithin(" 366 alice_one #one ", 90*time.Second)
				list, open := nicklist(seen, "#one", "alice_one")
				if !open || !list["alice_one"] || !list[classic] {
					t.Fatalf("hop %d: open %v, nicklist %v:\n%s", i, open, list, strings.Join(seen, "\n"))
				}
			}
		})
	}
}

// direct connects a plain client to server as nick, in ch, answering PINGs
// until the test ends.
func direct(t *testing.T, server, nick, ch string) {
	t.Helper()
	c, err := net.Dial("tcp", server)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "NICK %s\r\nUSER %s 0 * :%s\r\n", nick, nick, nick)
	sc := bufio.NewScanner(c)
	c.SetReadDeadline(time.Now().Add(90 * time.Second)) // a ceiling: Solanum takes 30s on a hostname it can't look up
	joined, seen := false, []string{}
	for sc.Scan() {
		l := sc.Text()
		seen = append(seen, l)
		f := strings.Fields(l)
		switch {
		case len(f) > 1 && f[0] == "PING":
			fmt.Fprintf(c, "PONG %s\r\n", f[1])
		case len(f) > 1 && (f[1] == "376" || f[1] == "422") && !joined:
			fmt.Fprintf(c, "JOIN %s\r\n", ch)
			joined = true
		case len(f) > 3 && f[1] == "366" && strings.EqualFold(f[3], ch):
			c.SetReadDeadline(time.Time{})
			go func() {
				for sc.Scan() {
					if p, ok := strings.CutPrefix(sc.Text(), "PING "); ok {
						fmt.Fprintf(c, "PONG %s\r\n", p)
					}
				}
			}()
			return
		}
	}
	t.Fatalf("%s never got into %s on %s (%v):\n%s", nick, ch, server, sc.Err(), strings.Join(seen, "\n"))
}
