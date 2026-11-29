// Package bouncer is the core of evrd: it owns the set of live upstream
// connections on this node, connecting and disconnecting on demand. It also
// tracks attached IRC clients and web chat sockets per user, so the client
// limit can be enforced and a user stopped everywhere at once.
//
// In a cluster a user's connections run only on the node that owns the user
// (see internal/cluster): SetOwnership tells the bouncer which users those
// are, and the cluster starts and stops users as ownership moves.
package bouncer

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4evrd/evrd/internal/history"
	"github.com/4evrd/evrd/internal/links"
	"github.com/4evrd/evrd/internal/messages"
	"github.com/4evrd/evrd/internal/store"
	"github.com/4evrd/evrd/internal/upstream"
	"github.com/4evrd/evrd/internal/version"
)

// ErrSuspended is returned when connecting a suspended user's network.
var ErrSuspended = errors.New("account suspended")

// ErrTooManyClients is returned when a user is at their client limit.
var ErrTooManyClients = errors.New("too many clients attached")

// ErrNotOwner is returned when connecting a network of a user this node
// doesn't own.
var ErrNotOwner = errors.New("this user is served by another node")

type Bouncer struct {
	store   store.Store
	history history.Store
	log     *slog.Logger

	mu      sync.Mutex
	ctx     context.Context
	conns   map[int64]*entry                // network id -> live connection
	netlog  netLogs                         // each network's connection log
	modsOff atomic.Pointer[map[string]bool] // modules switched off server-wide
	clients map[int64]map[*client]struct{}  // user id -> attached IRC clients
	streams map[int64]map[*client]struct{}  // user id -> open web chat sockets

	rmu   sync.Mutex
	reads map[int64]*netReads // network id -> unread state (networks run here)

	// owns reports whether this node runs a user; nil means every user (a
	// node outside a cluster, or a test).
	owns func(userID int64) bool
	// dial opens upstream connections for a user from a bind host ("" =
	// the node's policy); nil dials directly (ignoring bind hosts).
	dial func(ctx context.Context, userID int64, bind, host string, port int) (net.Conn, error)
	// links, when set, is the connection holder upstream connections live in.
	links       *links.Client
	shipped     string // the hash of the evrd-links shipped with this evrd
	resumeAfter <-chan struct{}

	// awayAfter is each user's pending auto-away (state.go's refreshAway).
	awayAfter map[int64]*time.Timer
	// awayAt is when each user auto-away has marked away went away.
	awayAt map[int64]time.Time

	// managed is managed mode's presentation (managed.go), nil when off;
	// lastIP each user's latest client's address, for WEBIRC.
	managed *Managed
	lastIP  map[int64]string

	holderMu sync.Mutex
	holder   HolderStatus // as last asked (Holder)
	holderAt time.Time

	// push hears of DMs and highlights that arrive while none of their
	// user's clients is attached (nil: no push notifications).
	push Pusher
}

// Pusher sends push notifications (internal/webpush): Notify is a line for
// the user that would notify them — a private message, or their nick in a
// channel — that arrived on n while none of their clients was attached (me:
// their nick there).
type Pusher interface {
	Notify(n store.Network, me string, m history.Message)
}

// SetPusher sends DMs and highlights to p while the user has no client
// attached. Call it before Start.
func (b *Bouncer) SetPusher(p Pusher) { b.push = p }

// SetDialer sets how upstream connections are opened (pacing, source
// addresses, bind hosts — see internal/outbound). Call it before Start.
func (b *Bouncer) SetDialer(dial func(ctx context.Context, userID int64, bind, host string, port int) (net.Conn, error)) {
	b.dial = dial
}

// SetLinks keeps upstream connections in the connection holder, so they
// survive evrd restarting (see internal/links). Call it before Start.
func (b *Bouncer) SetLinks(l *links.Client) { b.links = l }

// SetShippedHolder is the hash of the evrd-links shipped with this evrd
// (links.ShippedHash): a holder with the same hash is this release's.
func (b *Bouncer) SetShippedHolder(hash string) { b.shipped = hash }

// ResumeAfter holds back picking up the holder's links until ready is
// closed: the IRC clients it kept come back first (see client.Server).
func (b *Bouncer) ResumeAfter(ready <-chan struct{}) { b.resumeAfter = ready }

// HolderStatus is the connection holder as evrd sees it.
type HolderStatus struct {
	Configured bool   `json:"configured"`
	Reachable  bool   `json:"reachable"`
	Protocol   int    `json:"protocol,omitempty"`
	Hash       string `json:"hash,omitempty"` // "" for a holder from before it said
	// Version is evrd's when the holder is the evrd-links shipped with it.
	Version string `json:"version,omitempty"`
	// Older: the holder isn't the evrd-links shipped with this evrd, so a
	// restart of it would update it.
	Older bool `json:"older,omitempty"`
}

// holderTTL is how long Holder's answer is kept.
const holderTTL = 30 * time.Second

// Holder asks the connection holder about itself, at most every holderTTL.
func (b *Bouncer) Holder(ctx context.Context) HolderStatus {
	if b.links == nil {
		return HolderStatus{}
	}
	b.holderMu.Lock()
	defer b.holderMu.Unlock()
	if !b.holderAt.IsZero() && time.Since(b.holderAt) < holderTTL {
		return b.holder
	}
	st := HolderStatus{Configured: true}
	if hi, err := b.links.Hello(ctx); err == nil {
		st.Reachable, st.Protocol, st.Hash = true, hi.Protocol, hi.Hash
		switch {
		case b.shipped == "": // nothing to compare with
		case hi.Hash == b.shipped:
			st.Version = version.Version
		default:
			st.Older = true
		}
	}
	b.holder, b.holderAt = st, time.Now()
	return st
}

func linkID(networkID int64) string { return "n" + strconv.FormatInt(networkID, 10) }

// CloseStrayLinks closes held links no running network wants any more — a
// network switched off or deleted while evrd was down. Call it once the
// networks this node runs have started.
func (b *Bouncer) CloseStrayLinks(ctx context.Context) {
	if b.links == nil {
		return
	}
	held, err := b.links.List(ctx)
	if err != nil {
		b.log.Warn("connection holder", "err", err)
		return
	}
	b.mu.Lock()
	want := map[string]bool{}
	for id := range b.conns {
		want[linkID(id)] = true
	}
	b.mu.Unlock()
	for _, l := range held {
		if !want[l.Link] {
			b.log.Info("closing a held link no network wants", "link", l.Link)
			_ = b.links.Close(ctx, l.Link, "")
		}
	}
}

type entry struct {
	conn   *upstream.Conn
	userID int64
	cancel context.CancelFunc
}

func New(st store.Store, hist history.Store, log *slog.Logger) *Bouncer {
	return &Bouncer{
		store: st, history: hist, log: log, conns: map[int64]*entry{},
		clients: map[int64]map[*client]struct{}{}, streams: map[int64]map[*client]struct{}{},
		reads: map[int64]*netReads{},
	}
}

// SetOwnership makes the bouncer run only the users owns reports. Call it
// before Start.
func (b *Bouncer) SetOwnership(owns func(userID int64) bool) { b.owns = owns }

// Owns reports whether this node runs the user.
func (b *Bouncer) Owns(userID int64) bool { return b.owns == nil || b.owns(userID) }

// UserEvents is a user's activity feed: the newest events since since,
// newest first.
func (b *Bouncer) UserEvents(ctx context.Context, userID int64, since time.Time, limit int) ([]store.UserEvent, error) {
	return b.store.UserEvents(ctx, userID, since, limit)
}

// Ping checks the account database is reachable.
func (b *Bouncer) Ping(ctx context.Context) error { return b.store.Ping(ctx) }

// History exposes the chat history store.
func (b *Bouncer) History() history.Store { return b.history }

// DeleteNetwork disconnects a network and deletes it with its history.
func (b *Bouncer) DeleteNetwork(userID, networkID int64) error {
	b.Disconnect(networkID)
	b.dropReads(networkID)
	if err := b.store.DeleteNetwork(context.Background(), userID, networkID); err != nil {
		return err
	}
	b.netlog.drop(networkID)
	return b.history.DeleteNetwork(networkID)
}

// DeleteUser stops a user's connections and deletes the account, its
// networks and their history.
func (b *Bouncer) DeleteUser(userID int64) error {
	b.StopUser(userID)
	nets, err := b.store.ListNetworks(context.Background(), userID)
	if err != nil {
		return err
	}
	if err := b.store.DeleteUser(context.Background(), userID); err != nil {
		return err
	}
	for _, n := range nets {
		if err := b.history.DeleteNetwork(n.ID); err != nil {
			return err
		}
	}
	return nil
}

// Start records the governing context. Outside a cluster it also connects
// every enabled network of users who aren't suspended; in one, the cluster
// starts each user as this node takes them on.
func (b *Bouncer) Start(ctx context.Context) error {
	b.mu.Lock()
	b.ctx = ctx
	b.mu.Unlock()
	if b.owns != nil {
		return nil
	}

	nets, err := b.store.AllEnabledNetworks(ctx)
	if err != nil {
		return err
	}
	for _, n := range nets {
		if err := b.Connect(n.ID); err != nil {
			b.log.Warn("auto-connect failed", "network", n.Name, "err", err)
		}
	}
	return nil
}

// Connect starts (and marks enabled) the upstream connection for a network. A
// no-op if it's already running.
func (b *Bouncer) Connect(networkID int64) error { return b.connect(networkID, nil) }

// JumpServer reconnects a running network, starting at server i of its list
// (ZNC's Jump).
func (b *Bouncer) JumpServer(networkID int64, i int) error {
	if _, ok := b.ConnFor(networkID); !ok {
		return messages.Errorf("err.notConnected")
	}
	b.logNote(networkID, messages.T("log.jumping"))
	b.Disconnect(networkID)
	return b.connect(networkID, &i)
}

func (b *Bouncer) connect(networkID int64, jumpTo *int) error {
	n, err := b.store.NetworkByID(context.Background(), networkID)
	if err != nil {
		return err
	}
	u, err := b.store.UserByID(context.Background(), n.UserID)
	if err != nil {
		return err
	} else if u.Suspended {
		return ErrSuspended
	}
	if !b.Owns(n.UserID) {
		return ErrNotOwner
	}
	if _, ok := b.ConnFor(networkID); ok {
		return nil
	}
	b.initReads(n)

	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.conns[networkID]; ok {
		return nil
	}
	parent := b.ctx
	if parent == nil {
		parent = context.Background()
	}
	cctx, cancel := context.WithCancel(parent)
	var dial func(ctx context.Context, host string, port int) (net.Conn, error)
	if b.dial != nil {
		userID, bind := n.UserID, orElse(n.BindHost, u.BindHost)
		dial = func(ctx context.Context, host string, port int) (net.Conn, error) {
			return b.dial(ctx, userID, bind, host, port)
		}
	}
	var conn *upstream.Conn
	opts := upstream.Options{
		Persist: func(m history.Message) {
			if err := b.history.Add(m); err != nil {
				b.log.Warn("persist message", "err", err)
			}
			b.observe(n, conn.Nick(), m)
		},
		OnEvent:     func(e upstream.Event) { b.addNetworkEvent(n.UserID, n.ID, e.Kind, e.TitleText, e.DetailText) },
		OnLog:       func(e upstream.LogEntry) { b.netlog.add(networkID, e) },
		ModulesOff:  b.modulesOff,
		ClientIPs:   func() []string { return b.clientIPs(n.UserID) },
		AltNick:     u.DefaultAltNick,
		QuitMsg:     u.QuitMsg,
		CTCPReplies: u.CTCPReplies,
		Idle:        func() bool { return b.idle(n.UserID) },
		Version:     version.Version,
		WebIRC:      b.webIRC(n.UserID, orElse(n.Username, n.Nick)),
		OnChannels: func(channels []string) {
			if err := b.store.SetNetworkChannels(context.Background(), networkID, channels); err != nil {
				b.log.Warn("save channels", "network", n.Name, "err", err)
			}
		},
		Dial:   dial,
		JumpTo: jumpTo,
	}
	// a module attaching a channel (autoattach) saves it here
	opts.OnChannelSettings = func(m map[string]store.ChannelSettings) {
		if err := b.store.SetNetworkChannelSettings(context.Background(), networkID, m); err != nil {
			b.log.Warn("save channel settings", "network", n.Name, "err", err)
		}
	}
	opts.SaveModuleSetting = func(module, key, value string) {
		if err := b.saveModuleSetting(networkID, module, key, value); err != nil {
			b.log.Warn("save a module's setting", "network", n.Name, "module", module, "err", err)
		}
	}
	if !logsIn(n) {
		// the nick a client changed to outlives reconnects; a network that
		// logs in to services keeps to its own nick (the account's)
		opts.LastNick = n.LastNick
		opts.OnLastNick = func(nick string) {
			if err := b.store.SetNetworkLastNick(context.Background(), networkID, nick); err != nil {
				b.log.Warn("save the last nick", "network", n.Name, "err", err)
			}
		}
	}
	if m := b.managed; m != nil {
		opts.VersionReply, opts.ReplyFrom = m.VersionReply, m.ReplyFrom
		opts.QuitMsg = orElse(u.QuitMsg, m.QuitMessage)
		opts.NickGuard = m.NickGuard && !logsIn(n)
		if opts.NickGuard {
			if m.NickGuardGrace != nil {
				opts.NickGuardGrace = m.NickGuardGrace()
			}
			opts.GuardWarning, opts.PreferNick = m.GuardWarning, n.IdentifiedNick
			opts.OnIdentifiedNick = func(nick string) {
				if err := b.store.SetNetworkIdentifiedNick(context.Background(), networkID, nick); err != nil {
					b.log.Warn("save the identified nick", "network", n.Name, "err", err)
				}
			}
		}
	}
	if b.links != nil {
		opts.Links, opts.LinkID, opts.ResumeAfter = b.links, linkID(networkID), b.resumeAfter
		// evrd stopping (not this network): the holder keeps the link
		opts.Detaching = func() bool { return b.ctx != nil && b.ctx.Err() != nil }
	}
	conn = upstream.New(n, b.log, opts)
	b.conns[networkID] = &entry{conn: conn, userID: n.UserID, cancel: cancel}
	if u.AutoAway && len(b.clients[n.UserID])+len(b.streams[n.UserID]) == 0 {
		conn.SetAway(b.awayMessageLocked(u, b.awaySinceLocked(n.UserID))) // applied once registered
	}
	go conn.Run(cctx)
	b.log.Info("connecting network", "network", n.Name, "host", n.Host)
	b.logNote(networkID, messages.T("log.switchedOn"))

	return b.store.SetNetworkEnabled(context.Background(), networkID, true)
}

// Disconnect stops (and marks disabled) a network's connection.
func (b *Bouncer) Disconnect(networkID int64) error {
	b.mu.Lock()
	e := b.conns[networkID]
	delete(b.conns, networkID)
	b.mu.Unlock()
	if e != nil {
		e.cancel()
		b.logNote(networkID, messages.T("log.switchedOff"))
	}
	return b.store.SetNetworkEnabled(context.Background(), networkID, false)
}

// Reconfigure pushes settings that apply without reconnecting (quit
// message, flood protection, channel options, CTCP replies) to a running
// network.
func (b *Bouncer) Reconfigure(n store.Network) {
	conn, ok := b.ConnFor(n.ID)
	if !ok {
		return
	}
	u, err := b.store.UserByID(context.Background(), n.UserID)
	if err != nil {
		return
	}
	conn.Reconfigure(n, u.QuitMsg, u.CTCPReplies)
}

// EditChannels applies an edit of a network's saved channel list to its
// running link (see upstream.Conn.EditChannels).
func (b *Bouncer) EditChannels(networkID int64, before, after []string) {
	conn, ok := b.ConnFor(networkID)
	if !ok {
		return
	}
	var removed, added []string
	for _, ch := range before {
		if !containsFold(after, ch) {
			removed = append(removed, ch)
		}
	}
	for _, ch := range after {
		if !containsFold(before, ch) {
			added = append(added, ch)
		}
	}
	if len(removed) > 0 || len(added) > 0 {
		conn.EditChannels(removed, added)
	}
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// ReconfigureUser pushes a user's settings (quit message, CTCP replies) to
// all their running networks.
func (b *Bouncer) ReconfigureUser(userID int64) {
	nets, err := b.store.ListNetworks(context.Background(), userID)
	if err != nil {
		return
	}
	for _, n := range nets {
		b.Reconfigure(n)
	}
}

// SetChannelSettings changes one channel's options on a network (running
// or not) and saves them.
func (b *Bouncer) SetChannelSettings(networkID int64, ch string, f func(*store.ChannelSettings)) error {
	if conn, ok := b.ConnFor(networkID); ok {
		return b.store.SetNetworkChannelSettings(context.Background(), networkID, conn.SetChannelSettings(ch, f))
	}
	n, err := b.store.NetworkByID(context.Background(), networkID)
	if err != nil {
		return err
	}
	m := map[string]store.ChannelSettings{}
	for k, v := range n.ChannelSettings {
		m[k] = v
	}
	cs := m[strings.ToLower(ch)]
	f(&cs)
	if cs == (store.ChannelSettings{}) {
		delete(m, strings.ToLower(ch))
	} else {
		m[strings.ToLower(ch)] = cs
	}
	return b.store.SetNetworkChannelSettings(context.Background(), networkID, m)
}

// idle reports whether a user has no client attached (IRC or web).
func (b *Bouncer) idle(userID int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.clients[userID])+len(b.streams[userID]) == 0
}

// Reconnect restarts a running network's connection so new settings take
// effect; a network that isn't running stays down.
func (b *Bouncer) Reconnect(networkID int64) error {
	if _, ok := b.ConnFor(networkID); !ok {
		return nil
	}
	b.logNote(networkID, messages.T("log.settingsChanged"))
	b.Disconnect(networkID)
	return b.Connect(networkID)
}

// StopUser drops every upstream connection, attached client and web chat
// socket of a user — for suspension, deletion, and handing the user to
// another node. Networks stay enabled, so ResumeUser (here or on the next
// owner) brings them back.
func (b *Bouncer) StopUser(userID int64) {
	b.mu.Lock()
	var stop []*entry
	for id, e := range b.conns {
		if e.userID == userID {
			stop = append(stop, e)
			delete(b.conns, id)
		}
	}
	var kick []*client
	for c := range b.clients[userID] {
		kick = append(kick, c)
	}
	for c := range b.streams[userID] {
		kick = append(kick, c)
	}
	b.mu.Unlock()
	for _, e := range stop {
		e.cancel()
		b.dropReads(e.conn.NetworkID())
	}
	for _, c := range kick {
		c.close(DropRemoved)
	}
}

// ResumeUser reconnects a user's enabled networks, if this node runs them.
func (b *Bouncer) ResumeUser(userID int64) {
	if !b.Owns(userID) {
		return // the owner, if any, starts them
	}
	nets, err := b.store.ListNetworks(context.Background(), userID)
	if err != nil {
		return
	}
	for _, n := range nets {
		if n.Enabled {
			if err := b.Connect(n.ID); err != nil {
				b.log.Warn("resume network", "network", n.Name, "err", err)
			}
		}
	}
}

// ConnFor returns the running connection for a network, if any.
func (b *Bouncer) ConnFor(networkID int64) (*upstream.Conn, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.conns[networkID]
	if e == nil {
		return nil, false
	}
	return e.conn, true
}

// ChannelMember is nick's standing in channel as this node's connections
// see it: the first connection in the channel that has the nick, else
// Joined (some connection is in the channel and the nick isn't), else the
// zero Membership (no connection here is in the channel: unknown). Meant
// for managed mode, where every connection is on the one network.
func (b *Bouncer) ChannelMember(channel, nick string) upstream.Membership {
	b.mu.Lock()
	conns := make([]*upstream.Conn, 0, len(b.conns))
	for _, e := range b.conns {
		conns = append(conns, e.conn)
	}
	b.mu.Unlock()
	var out upstream.Membership
	for _, c := range conns {
		m := c.MemberOf(channel, nick)
		if m.Present {
			return m
		}
		out.Joined = out.Joined || m.Joined
	}
	return out
}

// NetworkSize is the network's users and channels from LUSERS, as the
// freshest of this node's connected connections last heard it. When that
// is older than maxAge it asks that connection again and waits for the
// answer until ctx ends (then it is the older count). Counts are -1 when
// no connection has said; meant for managed mode, where every connection
// is on the one network.
func (b *Bouncer) NetworkSize(ctx context.Context, maxAge time.Duration) upstream.Lusers {
	b.mu.Lock()
	conns := make([]*upstream.Conn, 0, len(b.conns))
	for _, e := range b.conns {
		conns = append(conns, e.conn)
	}
	b.mu.Unlock()
	var best *upstream.Conn
	cur := upstream.Lusers{Users: -1, Channels: -1}
	for _, c := range conns {
		if c.Status() != upstream.StatusConnected {
			continue
		}
		if l := c.Lusers(); best == nil || l.At.After(cur.At) {
			best, cur = c, l
		}
	}
	if best == nil || time.Since(cur.At) <= maxAge {
		return cur
	}
	asked := time.Now()
	best.AskLusers()
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return cur
		case <-t.C:
		}
		if l := best.Lusers(); !l.At.Before(asked) {
			return l
		}
	}
}

// logsIn reports whether a network's connection logs in to services:
// with a password (SASL or IDENTIFY), or with a command of the user's.
func logsIn(n store.Network) bool {
	switch n.Auth() {
	case store.AuthNone:
		return false
	case store.AuthCommand:
		return true
	}
	return n.Password != ""
}

// CurrentNick is a network's nick on the server now ("" when it has no
// connection).
func (b *Bouncer) CurrentNick(networkID int64) string {
	if c, ok := b.ConnFor(networkID); ok {
		return c.Nick()
	}
	return ""
}

// Status returns the live status for a network.
func (b *Bouncer) Status(networkID int64) upstream.Status {
	if c, ok := b.ConnFor(networkID); ok {
		return c.Status()
	}
	return upstream.StatusDisconnected
}

// AttachClient registers an attached IRC client for a user, refusing it when
// the user already has max clients (0 = unlimited). close is called, with
// why, to kick the client; Release the attachment when it detaches.
//
// A device that connects again while its last connection is still
// attached (a phone that lost signal and came back before evrd noticed)
// replaces it: the old one is closed as DropReplaced and doesn't count
// toward max. A device is its client password (ClientInfo.Device) on the
// same network, introducing itself the same way (ClientInfo.Signature);
// clients without one can't be told apart.
//
// Two clients sharing a client password look like one device, and would
// keep replacing each other, each reconnecting in turn. So the old
// connection is first asked whether it's still there (Attachment.Answers):
// one that answers is another client, left alone and attached alongside
// (Attachment.Sharing); only one that doesn't is a ghost.
func (b *Bouncer) AttachClient(userID int64, max int, info ClientInfo, close func(reason string)) (*Attachment, error) {
	return b.attach(userID, max, info, close, true)
}

// ReattachClient registers a client that was attached before evrd
// restarted (a held connection), as AttachClient but never replacing
// another: they were all there together.
func (b *Bouncer) ReattachClient(userID int64, info ClientInfo, close func(reason string)) (*Attachment, error) {
	return b.attach(userID, 0, info, close, false)
}

func (b *Bouncer) attach(userID int64, max int, info ClientInfo, close func(reason string), replace bool) (*Attachment, error) {
	b.mu.Lock()
	var same []*client
	var ask []func(time.Duration) bool
	for c := range b.clients[userID] {
		if replace && info.Device != "" && c.info.Device == info.Device && slices.Equal(c.info.Networks, info.Networks) &&
			(info.Signature == "" || c.info.Signature == "" || info.Signature == c.info.Signature) {
			same, ask = append(same, c), append(ask, c.answers)
		}
	}
	b.mu.Unlock()

	alive := make([]bool, len(same))
	var wg sync.WaitGroup
	for i, f := range ask {
		if f != nil {
			wg.Go(func() { alive[i] = f(answerWait) })
		}
	}
	wg.Wait()

	b.mu.Lock()
	set := b.clients[userID]
	var ghosts []*client
	var sharing []ClientInfo
	for i, c := range same {
		if _, ok := set[c]; !ok {
			continue // gone meanwhile
		}
		if alive[i] {
			sharing = append(sharing, c.info)
			continue
		}
		ghosts = append(ghosts, c)
		delete(set, c)
	}
	if len(ghosts) > 0 {
		defer func() {
			for _, c := range ghosts {
				c.close(DropReplaced)
			}
		}()
	}
	if max > 0 && len(set) >= max {
		b.mu.Unlock()
		return nil, ErrTooManyClients
	}
	if set == nil {
		set = map[*client]struct{}{}
		b.clients[userID] = set
	}
	info.ID, info.Kind, info.Since = nextClientID(), "irc", time.Now()
	if len(ghosts) > 0 && info.Software == "" {
		info.Software = ghosts[0].info.Software
	}
	c := &client{close: close, info: info}
	set[c] = struct{}{}
	b.mu.Unlock()
	b.noteIP(userID, info.IP)
	b.seen(userID)
	b.refreshAway(userID)
	return &Attachment{b: b, userID: userID, c: c, replaced: len(ghosts) > 0, sharing: sharing}, nil
}

// TrackStream registers an open web chat socket, so StopUser can close it
// and it counts as attached. Release it when the socket closes.
func (b *Bouncer) TrackStream(userID int64, info ClientInfo, close func(reason string)) *Attachment {
	b.mu.Lock()
	if b.streams[userID] == nil {
		b.streams[userID] = map[*client]struct{}{}
	}
	info.ID, info.Kind, info.Since = nextClientID(), "web", time.Now()
	c := &client{close: close, info: info}
	b.streams[userID][c] = struct{}{}
	b.mu.Unlock()
	b.seen(userID)
	b.refreshAway(userID)
	return &Attachment{b: b, userID: userID, c: c, web: true}
}

// Clients is the number of IRC clients a user has attached.
func (b *Bouncer) Clients(userID int64) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.clients[userID])
}

// ClientsByUser is the number of attached IRC clients per user.
func (b *Bouncer) ClientsByUser() map[int64]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[int64]int, len(b.clients))
	for uid, set := range b.clients {
		out[uid] = len(set)
	}
	return out
}

// Usage is a server-wide snapshot for the admin overview.
type Usage struct {
	ConnectedNetworks int `json:"connectedNetworks"`
	AttachedClients   int `json:"attachedClients"`
}

func (b *Bouncer) Usage() Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := Usage{}
	for _, e := range b.conns {
		if e.conn.Status() == upstream.StatusConnected {
			u.ConnectedNetworks++
		}
	}
	for _, set := range b.clients {
		u.AttachedClients += len(set)
	}
	return u
}

// PruneLoop is periodic housekeeping until ctx is done. Every node trims the
// backlog of the users it runs to their limit. The leader (one node in a
// cluster; nil leader means this node) also drops the history of networks
// that no longer exist (deleted by evrctl, or while their owner was down),
// expired web sessions, and leases of deleted users.
// backlog returns a user's line limit (0 = keep everything).
func (b *Bouncer) PruneLoop(ctx context.Context, interval time.Duration, backlog func(store.User) int, leader func() bool) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		b.prune(backlog, leader == nil || leader())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (b *Bouncer) prune(backlog func(store.User) int, leader bool) {
	users, err := b.store.ListUsers(context.Background())
	if err != nil {
		b.log.Warn("prune: list users", "err", err)
		return
	}
	for _, u := range users {
		keep := backlog(u)
		if keep <= 0 || !b.Owns(u.ID) {
			continue
		}
		nets, err := b.store.ListNetworks(context.Background(), u.ID)
		if err != nil {
			continue
		}
		for _, n := range nets {
			if err := b.history.Prune(n.ID, keep); err != nil {
				b.log.Warn("prune backlog", "network", n.ID, "err", err)
			}
		}
	}
	if !leader {
		return
	}
	b.dropOrphanHistory(users)
	if err := b.store.PruneUserEvents(context.Background(), time.Now().AddDate(0, 0, -30)); err != nil {
		b.log.Warn("prune activity feed", "err", err)
	}
	if err := b.store.DeleteClientDisconnectsBefore(context.Background(), time.Now().Add(-dropsKept)); err != nil {
		b.log.Warn("prune client disconnects", "err", err)
	}
	if err := b.store.DeleteIRCSignInsBefore(context.Background(), time.Now().Add(-dropsKept)); err != nil {
		b.log.Warn("prune irc sign-ins", "err", err)
	}
	if err := b.store.DeleteExpiredSessions(context.Background(), time.Now()); err != nil {
		b.log.Warn("expire sessions", "err", err)
	}
	if err := b.store.DeleteOrphanLeases(context.Background()); err != nil {
		b.log.Warn("drop leases of deleted users", "err", err)
	}
}

// dropOrphanHistory deletes history whose network is gone.
func (b *Bouncer) dropOrphanHistory(users []store.User) {
	exists := map[int64]bool{}
	for _, u := range users {
		nets, err := b.store.ListNetworks(context.Background(), u.ID)
		if err != nil {
			return // can't tell what exists; don't delete anything
		}
		for _, n := range nets {
			exists[n.ID] = true
		}
	}
	ids, err := b.history.Networks()
	if err != nil {
		b.log.Warn("list history", "err", err)
		return
	}
	for _, id := range ids {
		if !exists[id] {
			if err := b.history.DeleteNetwork(id); err != nil {
				b.log.Warn("drop orphan history", "network", id, "err", err)
			} else {
				b.log.Info("dropped history of a deleted network", "network", id)
			}
		}
	}
}

func orElse(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

// SetModulesOff switches modules off (or back on) server-wide, at once on
// every running connection.
func (b *Bouncer) SetModulesOff(names []string) {
	off := map[string]bool{}
	for _, n := range names {
		off[strings.ToLower(n)] = true
	}
	b.modsOff.Store(&off)
	b.mu.Lock()
	conns := make([]*upstream.Conn, 0, len(b.conns))
	for _, e := range b.conns {
		conns = append(conns, e.conn)
	}
	b.mu.Unlock()
	for _, c := range conns {
		c.RestartModules()
	}
}

// ModulesOff are the modules switched off server-wide.
func (b *Bouncer) ModulesOff() map[string]bool { return b.modulesOff() }

func (b *Bouncer) modulesOff() map[string]bool {
	if p := b.modsOff.Load(); p != nil {
		return *p
	}
	return nil
}
