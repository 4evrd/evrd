package client

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4evrd/evrd/internal/accounts"
	"github.com/4evrd/evrd/internal/bouncer"
	"github.com/4evrd/evrd/internal/config"
	"github.com/4evrd/evrd/internal/history"
	"github.com/4evrd/evrd/internal/store"
	"github.com/4evrd/evrd/internal/testirc"
	"github.com/4evrd/evrd/internal/upstream"
)

type rig struct {
	t    *testing.T
	st   store.Store
	hist history.Store
	addr string // evrd's IRC listener
	b    *bouncer.Bouncer
	acc  *accounts.Service
	srv  *Server
	ctx  context.Context
	user store.User
	logs *syncBuffer  // evrd's log
	irc  *testirc.Log // what the fake network received
}

// syncBuffer is a bytes.Buffer safe to write from the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// scratchDir is a temp dir removed when the test ends, best effort: the
// bouncer's goroutines may still be finishing writes as the test returns,
// which would make t.TempDir's cleanup fail the test.
func scratchDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "evrd-client-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newRig(t *testing.T) *rig { return newRigCaps(t, "") }

// newRigCaps is newRig with a network that offers caps.
func newRigCaps(t *testing.T, caps string) *rig { t.Helper(); return newRigAt(t, caps, "") }

// newRigAt is newRigCaps with its networks on the IRC server at server
// (host:port) rather than a fake one; "" for the fake.
func newRigAt(t *testing.T, caps, server string) *rig {
	t.Helper()
	data := scratchDir(t) // registered first, so removed last
	st, err := store.Open("sqlite:" + filepath.Join(data, "evrd.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	acc := accounts.New(st, config.Limits{MaxNetworks: 3, MaxClients: 5})
	hist, err := history.Open(filepath.Join(data, "history"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hist.Close() })
	b := bouncer.New(st, hist, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b.Start(ctx)

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	srv := NewServer(b, acc, log, "", "")
	srv.followEvery = 100 * time.Millisecond
	srv.lsWait = 200 * time.Millisecond
	go srv.ListenAndServe(ctx, []string{"irc+insecure://" + addr})

	u, err := acc.Create(accounts.CreateInput{Username: "alice", Password: "alice-password"})
	if err != nil {
		t.Fatal(err)
	}
	ircLog := &testirc.Log{}
	ident := "" // the nick, on the fake
	if server == "" {
		server = testirc.StartCaps(t, ircLog, caps)
	} else {
		ident = "alice" // ircd-hybrid turns away an ident with a _
	}
	host, port, _ := net.SplitHostPort(server)
	var p int
	fmt.Sscan(port, &p)
	for _, name := range []string{"one", "two"} {
		st.CreateNetwork(context.Background(), store.Network{UserID: u.ID, Name: name, Host: host, Port: p, Nick: "alice_" + name, Username: ident, Channels: []string{"#" + name}})
	}
	for i := 0; i < 50; i++ { // wait for the listener
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return &rig{t: t, st: st, hist: hist, addr: addr, b: b, acc: acc, srv: srv, ctx: ctx, user: u, logs: logs, irc: ircLog}
}

type ircClient struct {
	t  *testing.T
	c  net.Conn
	sc *bufio.Scanner
}

func (r *rig) attach(pass string, caps ...string) *ircClient {
	r.t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { c.Close() })
	ic := &ircClient{t: r.t, c: c, sc: bufio.NewScanner(c)}
	if len(caps) > 0 {
		ic.send("CAP LS 302")
		ic.send("CAP REQ :" + strings.Join(caps, " "))
		ic.send("CAP END")
	}
	ic.send("PASS " + pass)
	ic.send("NICK alice")
	ic.send("USER alice 0 * :alice")
	return ic
}

func (ic *ircClient) send(line string) { fmt.Fprintf(ic.c, "%s\r\n", line) }

// expect reads until a line contains want, failing after a timeout. want
// is evrd's text as written; over IRC it comes in ASCII (ircText).
func (ic *ircClient) expect(want string) string {
	ic.t.Helper()
	want = ircText(want)
	ic.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var seen []string
	for ic.sc.Scan() {
		line := ic.sc.Text()
		if strings.Contains(line, want) {
			return line
		}
		seen = append(seen, line)
	}
	ic.t.Fatalf("never got %q; saw:\n%s", want, strings.Join(seen, "\n"))
	return ""
}

// expectAll reads until every one of wants has been seen, in any order.
func (ic *ircClient) expectAll(wants ...string) {
	ic.t.Helper()
	left := map[string]bool{}
	for _, w := range wants {
		left[ircText(w)] = true
	}
	ic.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var seen []string
	for len(left) > 0 && ic.sc.Scan() {
		line := ic.sc.Text()
		for w := range left {
			if strings.Contains(line, w) {
				delete(left, w)
			}
		}
		seen = append(seen, line)
	}
	if len(left) > 0 {
		ic.t.Fatalf("never got %v; saw:\n%s", wants, strings.Join(seen, "\n"))
	}
}

func (r *rig) network(name string) store.Network {
	nets, _ := r.st.ListNetworks(context.Background(), 1)
	n, _ := findNetwork(nets, name)
	return n
}

// eventually retries cond for a moment: the store is written asynchronously.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 250; i++ { // 5s: CI machines are slower
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// chat is a buffer's messages without channel events.
func chat(h history.Store, netID int64, target string) []history.Message {
	all, _ := h.Recent(netID, target, 50)
	var out []history.Message
	for _, m := range all {
		if isChat(m.Kind) {
			out = append(out, m)
		}
	}
	return out
}

func TestStatusHelpAndNetworks(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect(" 001 ")
	ic.expect("JOIN #one")
	ic.send("PRIVMSG *status :help")
	ic.expect(":*status!status@evrd PRIVMSG alice_one :evrd commands")
	ic.send("PRIVMSG *status :listnetworks") // ZNC alias
	ic.expect("* one")
	ic.expect("2 networks.")
	ic.send("PRIVMSG *status :bogus")
	ic.expect(`Unknown command "bogus"`)
}

func TestJoinPartAreSaved(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect("JOIN #one")
	ic.send("JOIN #new")
	ic.expect("JOIN #new")
	eventually(t, "#new saved", func() bool { return strings.Join(r.network("one").Channels, " ") == "#one #new" })
	ic.send("PART #one")
	ic.expect("PART #one")
	eventually(t, "#one forgotten", func() bool { return strings.Join(r.network("one").Channels, " ") == "#new" })
}

func TestNickChangeFollowsTheServer(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect("NICK alice_one") // client nick -> upstream nick
	ic.send("NICK renamed")
	ic.expect(":alice_one!u@h NICK renamed")
	ic.send("PRIVMSG *status :info")
	ic.expect("PRIVMSG renamed :Account alice")
}

// A client attaching to a connection that's up keeps the nick in use, as
// ZNC and soju do: its registration NICK isn't sent on, it's welcomed under
// the network's nick and told of it.
func TestAttachKeepsTheNickInUse(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect("JOIN #one")
	ic.send("NICK TheLion")
	ic.expect(":alice_one!u@h NICK TheLion")
	eventually(t, "the last nick saved", func() bool { return r.network("one").LastNick == "TheLion" })
	ic.c.Close()

	again := r.attach("alice/one:alice-password") // registers as alice
	again.expect(" 001 TheLion ")
	again.expect(":alice!alice@evrd NICK TheLion")
	again.expect("JOIN #one")
	for _, l := range r.irc.Lines() {
		if l == "NICK alice" {
			t.Fatalf("the client's registration nick went to the network: %q", r.irc.Lines())
		}
	}
	if n, _ := r.b.ConnFor(r.network("one").ID); n.Nick() != "TheLion" {
		t.Fatalf("on %s", n.Nick())
	}
}

func TestNoticesAndActionsAreRecorded(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect("JOIN #one")
	ic.send("NOTICE #one :heads up")
	ic.send("PRIVMSG #one :\x01ACTION waves\x01")
	ic.send("PRIVMSG bob :\x01VERSION\x01")
	n := r.network("one")
	eventually(t, "notice and action saved", func() bool {
		msgs := chat(r.hist, n.ID, "#one")
		return len(msgs) == 2 && msgs[0].Kind == "notice" && msgs[1].Kind == "action" && msgs[1].Text == "waves"
	})
	if msgs, _ := r.hist.Recent(n.ID, "bob", 10); len(msgs) != 0 {
		t.Fatalf("a CTCP VERSION was saved: %+v", msgs)
	}
}

func TestCapReqIsAllOrNothing(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password", "server-time", "bogus-cap")
	ic.expect("CAP * NAK :server-time bogus-cap")
	ic.expect(" 001 ")
	ic.send("CAP REQ :echo-message")
	ic.expect("ACK :echo-message")
	ic.send("CAP LIST")
	ic.expect("LIST :cap-notify echo-message")
}

func TestJumpAndNetworkManagement(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect("JOIN #one")

	ic.send("PRIVMSG *status :jump two")
	ic.expect("PART #one :jumped to two")
	ic.expect("NICK alice_two")
	ic.expect("Jumped from one to two")
	ic.expect("JOIN #two")
	// Traffic now goes to network two.
	ic.send("PRIVMSG #two :hi two")
	n := r.network("two")
	eventually(t, "message on two", func() bool {
		msgs := chat(r.hist, n.ID, "#two")
		return len(msgs) == 1 && msgs[0].Text == "hi two"
	})

	// and back: its channels come again (they were left on the way out)
	ic.send("PRIVMSG *status :jumpnetwork one")
	ic.expect("PART #two :jumped to one")
	ic.expect("Jumped from two to one")
	ic.expect("JOIN #one")
	ic.expect(" 366 alice_one #one ")
	ic.send("PRIVMSG *status :jumpnetwork two")
	ic.expect("JOIN #two")

	ic.send("PRIVMSG *status :delnetwork two")
	ic.expect("You're on two")
	ic.send("PRIVMSG *status :addnetwork three irc.example.org 6667")
	ic.expect("Added three (irc.example.org:6667, nick alice)")
	ic.send("PRIVMSG *status :addnetwork four irc.example.org")
	ic.expect("limit of 3 networks")
	ic.send("PRIVMSG *status :delnetwork three")
	ic.expect("Removed three")

	// the message and the server's JOIN, once both are saved
	eventually(t, "#two history saved", func() bool { m, _ := r.hist.Recent(n.ID, "#two", 10); return len(m) == 2 })
	ic.send("PRIVMSG *status :playback #two")
	ic.expect("] hi two")                   // playback carries a timestamp for clients without server-time
	ic.expect("Replayed 1 line(s) of #two") // the JOIN isn't replayed to a plain client
}

func TestChannelEventsAreSavedAndReplayed(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password", "server-time")
	ic.expect("JOIN #one")
	for _, l := range []string{
		":ann!u@h JOIN #one",
		":fake 353 alice_one = #one :@alice_one +bob",
		":bob!u@h NICK robert",
		":ann!u@h TOPIC #one :new topic",
		":robert!u@h QUIT :gone",
		":ann!u@h MODE #one +o ann",
		":ann!u@h KICK #one alice_one :bye",
	} {
		ic.send("SIMULATE " + l) // forwarded raw to the fake server, which echoes it
	}
	n := r.network("one")
	want := []string{
		"join alice_one", "join ann", "nick bob robert", "topic ann new topic",
		"quit robert gone", "mode ann +o ann", "kick ann alice_one bye",
	}
	eventually(t, "events saved", func() bool {
		msgs, _ := r.hist.Recent(n.ID, "#one", 50)
		return len(msgs) == len(want)
	})
	msgs, _ := r.hist.Recent(n.ID, "#one", 50)
	for i, m := range msgs {
		if got := strings.Join(strings.Fields(m.Kind+" "+m.Sender+" "+m.Extra+" "+m.Text), " "); got != want[i] {
			t.Errorf("event %d: got %q, want %q", i, got, want[i])
		}
	}
	// Kicked: still saved, so a reconnect rejoins.
	if ch := r.network("one").Channels; len(ch) != 1 || ch[0] != "#one" {
		t.Fatalf("kick dropped the saved channel: %v", ch)
	}

	// replayed only to clients that take events as such (see
	// TestPlaybackInBatches); a plain client gets none
	again := r.attach("alice/one:alice-password", "server-time")
	if seen := again.until("\x01VERSION\x01"); anyHas(seen, "robert") || anyHas(seen, "new topic") {
		t.Fatalf("events in a plain client's backlog: %q", seen)
	}
}

func TestStatusShowAndSet(t *testing.T) {
	r := newRig(t)
	ic := r.attach("alice/one:alice-password")
	ic.expect("JOIN #one")

	ic.send("PRIVMSG *status :set realname Alice Liddell")
	ic.expect("Saved realname = Alice Liddell on one. Reconnecting")
	ic.send("PRIVMSG *status :set two password hunter22")
	ic.expect("Saved password = (hidden) on two.")
	ic.send("PRIVMSG *status :set two name one")
	ic.expect("You already have a network called one.")
	ic.send("PRIVMSG *status :set port +7000")
	ic.expect("Saved port = +7000")
	ic.send("PRIVMSG *status :show")
	ic.expect("server 1: 127.0.0.1:7000 (TLS)")
	ic.expect("realname Alice Liddell")
	ic.send("PRIVMSG *status :set nick bad nick!")
	ic.expect("Nicks can't contain")

	if n := r.network("two"); n.Password != "hunter22" {
		t.Fatalf("password not saved: %+v", n)
	}
	ic.send("PRIVMSG *status :set two password -")
	ic.expect("(cleared)")
	eventually(t, "password cleared", func() bool { return r.network("two").Password == "" })
}

func TestModulesFromStatus(t *testing.T) {
	r := newRig(t)
	ic := r.attached() // (connected: the alias needs the link's modules running)
	ic.send("PRIVMSG *status :loadmod nosuch")
	ic.expect(`No module "nosuch"`)
	ic.send("PRIVMSG *status :loadmod alias")
	ic.expect("alias is on for one.")
	ic.send("PRIVMSG *status :modset alias aliases hi = /msg %1 hello | yo = /msg %1 yo")
	ic.expect("Set alias's aliases on one.")
	eventually(t, "saved", func() bool {
		m := r.network("one").Modules["alias"]
		return m.Enabled && m.Settings["aliases"] == "hi = /msg %1 hello\nyo = /msg %1 yo"
	})
	ic.send("PRIVMSG *status :modset kickrejoin delay soon")
	ic.expect("must be a whole number")
	ic.send("PRIVMSG *status :modules")
	ic.expect("alias      ON")
	// the alias works at once, from this client: sent as the user's own
	// message, so it's saved like one
	ic.send("HI #one")
	n := r.network("one")
	eventually(t, "the alias's message saved", func() bool {
		for _, m := range chat(r.hist, n.ID, "#one") {
			if m.Text == "hello" {
				return true
			}
		}
		return false
	})
	ic.send("PRIVMSG *status :unloadmod alias")
	ic.expect("alias is off for one.")
	eventually(t, "off", func() bool { return !r.network("one").Modules["alias"].Enabled })
}

func TestAJumpSendsTheNewNetworksISupport(t *testing.T) {
	r := newRigCaps(t, "evrd.test/whox") // the fake network sends a 005
	ic := r.attach("alice/one:alice-password")
	ic.expect("JOIN #one")
	two := r.network("two").ID
	r.b.Connect(two)
	eventually(t, "two's 005 in", func() bool {
		c, ok := r.b.ConnFor(two)
		return ok && c.Status() == upstream.StatusConnected && len(c.ISupport()) > 0
	})

	ic.send("PRIVMSG *status :jumpnetwork two")
	ic.expect("NICK alice_two")
	ic.expect(" 005 alice_two WHOX") // mIRC takes the network's name and the like from it
	ic.expect("Jumped from one to two")
}
