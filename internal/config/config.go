// Package config loads evrd's runtime configuration.
package config

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/4evrd/evrd/internal/realip"
)

// Config is evrd's runtime configuration.
type Config struct {
	// Listen holds listener URLs, e.g. "ircs://:6697",
	// "irc+insecure://127.0.0.1:6667", "wss://:8097", "unix:///run/evrd.sock".
	Listen []string
	// DB is the storage DSN, e.g. "postgres://evrd:pass@db/evrd" or
	// "sqlite:/var/lib/evrd/evrd.db".
	DB string
	// History is where chat history is kept: "scylla://host1,host2/keyspace"
	// for a shared ScyllaDB (needed to run several evrd nodes), or
	// "pebble:/var/lib/evrd/history" for an embedded store on local disk
	// (one evrd process only).
	History string
	// API is the HTTP/WebSocket API listen address.
	API string
	// TLSCert and TLSKey are the cert/key for ircs:// listeners. If empty, a
	// self-signed cert is generated at startup (fine for dev).
	TLSCert string
	TLSKey  string
	// TLS says where the certificate for evrd's TLS listeners (the IRC
	// ports, and HTTPSListen) comes from.
	TLS TLS
	// HTTPSListen, when set (e.g. ":443"), makes evrd serve the web app and
	// API over HTTPS itself; HTTPListen (e.g. ":80") then sends browsers to
	// it and answers Let's Encrypt's challenges. Unset, a proxy in front of
	// evrd handles HTTPS.
	HTTPSListen string
	HTTPListen  string
	// LinksSocket, when set, is the connection holder's socket (evrd-links,
	// internal/links): upstream connections live there and survive evrd
	// restarting. Single node only.
	LinksSocket string
	// KeepClientsOut (hold_clients no) keeps IRC clients out of the holder:
	// evrd listens itself, and its restarts disconnect them.
	KeepClientsOut bool
	// ClientPingTimeout is how long evrd waits for an IRC client it pinged
	// (after 90 quiet seconds) to answer before dropping it; 0 never pings.
	ClientPingTimeout time.Duration
	// ProvisionToken, when set, turns on the provisioning API
	// (/api/provision/…) for tools that create accounts and their networks,
	// like a migration from another bouncer. Callers send it as a bearer token.
	ProvisionToken string
	// WebRoot, when set, is the built web app (web/build) for evrd to serve
	// itself on the API address, so no separate web server is needed.
	WebRoot string

	// Chroot and User confine evrd once it has read its config, keys and
	// certificates: it chroots to Chroot and runs as User from then on (and
	// on OpenBSD also unveils and pledges). Paths under Chroot (db, history,
	// web_root) are used as seen from inside it.
	Chroot string
	User   string

	// PublicURL is where the web app is served, e.g. https://bnc.example.org.
	// The OIDC callback is PublicURL + /auth/callback.
	PublicURL string
	// IRCHost is the hostname shown to users for attaching a native client.
	IRCHost string
	// IRCSTS is how long IRC clients are told (IRCv3 sts) to connect with
	// TLS only, when evrd has a TLS listener and a certificate they trust;
	// 0 turns it off.
	IRCSTS time.Duration

	Auth     Auth
	Limits   Limits
	Cluster  Cluster
	Outbound Outbound
	Metrics  Metrics
	// Managed is managed mode (managed.go): off unless "managed yes".
	Managed Managed
	// WebPush is IRCv3 draft/webpush: push notifications for DMs and
	// highlights while none of an account's clients is attached.
	WebPush WebPush
	// ModulesOff are modules (internal/modules) switched off server-wide.
	ModulesOff []string
	Secrets    Secrets
	// NetworkDirectory is where the list of IRC networks users pick from
	// comes from (internal/directory): an http(s) URL or a local file.
	// Empty turns it off.
	NetworkDirectory string
	// UpdateCheck is where evrd looks for new releases (internal/update):
	// a GitHub-style "latest release" JSON URL. Empty turns it off.
	UpdateCheck string
	// SelfUpdate lets admins install a new release from the web app.
	SelfUpdate bool
	// UpdateDir is where installed updates are kept (relative: the working
	// directory, the data volume in the image).
	UpdateDir string
	// IdentFile is an oidentd user config (~/.oidentd.conf of the user evrd
	// runs as) that evrd keeps up to date from users' bind hosts, so
	// networks see their idents (internal/identfile). Empty: none.
	IdentFile string
	// IdentdListen is where evrd answers ident (RFC 1413) queries itself
	// (internal/identd), e.g. ":113". Empty: off.
	IdentdListen string

	// WriteConf (settings_write_conf) makes evrd write settings changed in
	// the admin UI back into this file, on every node.
	WriteConf bool
	// Path is the file this was loaded from ("" for none).
	Path string
	// fromFile records the directives the file set.
	fromFile map[string]bool
}

// WebPush configures push notifications (IRCv3 draft/webpush, the
// webpush_* directives; internal/webpush).
type WebPush struct {
	// Enabled offers draft/webpush to clients (webpush yes, the default).
	Enabled bool
	// Delay holds a push back; one for a line read meanwhile on another
	// client isn't sent. 0 pushes at once.
	Delay time.Duration
	// Subscriber is the VAPID contact push services see (an https: or
	// mailto: URL); empty: public_url.
	Subscriber string
	// MaxSubscriptions is how many an account may register on a network.
	MaxSubscriptions int
	// Expiration is how long a subscription lasts without its client
	// registering it again.
	Expiration time.Duration
	// KeyFile is the VAPID private key (PEM), made the first time
	// (relative: the working directory, the data volume in the image).
	// Every node of a cluster needs the same one.
	KeyFile string
}

// PushSubscriber is the VAPID contact: webpush_subscriber, else public_url
// ("": the push service's default).
func (c *Config) PushSubscriber() string {
	if c.WebPush.Subscriber != "" {
		return c.WebPush.Subscriber
	}
	return c.PublicURL
}

// DefaultVAPIDKeyFile is where the VAPID key is kept, under the working
// directory.
const DefaultVAPIDKeyFile = "webpush-vapid.pem"

// minPushExpiration is the shortest webpush_expiration (Ergo's minimum):
// a subscription must outlive a few days without the app.
const minPushExpiration = 3 * 24 * time.Hour

// parseDays is a duration that may also be in days ("30d").
func parseDays(v string) (time.Duration, error) {
	if d, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, fmt.Errorf("want a duration (e.g. 720h or 30d), got %q", v)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return time.ParseDuration(v)
}

// TLS configures where certificates come from.
type TLS struct {
	// Source is "files" (TLSCert and TLSKey), "acme" (Let's Encrypt, or
	// another ACME CA) or "selfsigned". Empty: files when TLSCert is set,
	// else selfsigned.
	Source string
	// ACMEEmail is the contact for the CA's expiry and policy mail.
	ACMEEmail string
	// ACMEHosts are the names to get certificates for. Empty: public_url's
	// host and irc_host.
	ACMEHosts []string
	// ACMECA is the CA's ACME directory URL. Empty: Let's Encrypt.
	ACMECA string
}

// TLSSource is the certificate source in effect.
func (c *Config) TLSSource() string {
	if c.TLS.Source != "" {
		return c.TLS.Source
	}
	if c.TLSCert != "" && c.TLSKey != "" {
		return "files"
	}
	return "selfsigned"
}

// CertHosts are the names evrd's certificate must cover: acme_hosts, or
// public_url's host and irc_host.
func (c *Config) CertHosts() []string {
	var out []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	if len(c.TLS.ACMEHosts) > 0 {
		for _, h := range c.TLS.ACMEHosts {
			add(h)
		}
		return out
	}
	if u, err := url.Parse(c.PublicURL); err == nil {
		add(u.Hostname())
	}
	add(c.IRCHost)
	return out
}

// ACMEHosts are the CertHosts a public CA will sign: not IPs, localhost or
// single labels.
func (c *Config) ACMEHosts() []string {
	var out []string
	for _, h := range c.CertHosts() {
		if net.ParseIP(h) != nil || h == "localhost" || !strings.Contains(h, ".") ||
			strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
			continue
		}
		out = append(out, h)
	}
	return out
}

// CheckSignIn refuses settings that leave no way to sign in to the web app:
// password sign-in off with no single sign-on to use instead.
func (c *Config) CheckSignIn() error {
	if !c.Auth.PasswordLogin && !c.Auth.OIDCEnabled() {
		return errors.New("set up single sign-on before turning off password sign-in — otherwise nobody can sign in to the web app")
	}
	return nil
}

// CheckTLS reports a certificate setup that can't work.
func (c *Config) CheckTLS() error {
	switch c.TLSSource() {
	case "acme":
		if len(c.ACMEHosts()) == 0 {
			return errors.New("Let's Encrypt needs a public host name: set the public URL, the IRC host name or the certificate host names")
		}
	case "files":
		if c.TLSCert == "" || c.TLSKey == "" {
			return errors.New("certificate files: set both the certificate and the key file")
		}
	}
	return nil
}

// Secrets configures encryption of saved network passwords. Every node must
// have the same key; keep it out of the database and its backups.
type Secrets struct {
	// Key is 32 bytes, base64 or hex (evrctl genkey makes one). KeyFile
	// reads it from a file instead (EVRD_SECRET_KEY works too).
	Key     string
	KeyFile string
	// Old keys still decrypt (for rotating); evrd re-encrypts everything
	// under Key at startup.
	Old []string
}

// SecretKeys decodes the configured keys. A nil current key means secrets
// are stored unencrypted.
func (c *Config) SecretKeys() (current []byte, old [][]byte, err error) {
	key := c.Secrets.Key
	if key == "" && c.Secrets.KeyFile != "" {
		b, err := os.ReadFile(c.Secrets.KeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("secret_key_file: %w", err)
		}
		key = strings.TrimSpace(string(b))
	}
	if key != "" {
		if current, err = decodeKey(key); err != nil {
			return nil, nil, fmt.Errorf("secret_key: %w", err)
		}
	}
	for _, o := range c.Secrets.Old {
		k, err := decodeKey(o)
		if err != nil {
			return nil, nil, fmt.Errorf("secret_key_old: %w", err)
		}
		old = append(old, k)
	}
	return current, old, nil
}

func decodeKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, dec := range []func(string) ([]byte, error){
		hex.DecodeString, base64.StdEncoding.DecodeString, base64.RawStdEncoding.DecodeString,
		base64.URLEncoding.DecodeString, base64.RawURLEncoding.DecodeString,
	} {
		if b, err := dec(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, errors.New("want 32 bytes, base64 or hex (evrctl genkey makes one)")
}

// Metrics configures OpenTelemetry export and the store dashboards read
// back from (VictoriaMetrics: it accepts OTLP and answers PromQL).
type Metrics struct {
	// OTLPEndpoint is the OTLP/HTTP metrics URL, e.g.
	// http://victoriametrics:8428/opentelemetry/v1/metrics. Empty: no export.
	OTLPEndpoint string
	Interval     time.Duration
	// TracesEndpoint is the OTLP/HTTP traces URL, e.g.
	// http://jaeger:4318/v1/traces. Empty: no tracing.
	TracesEndpoint string
	// QueryURL is the Prometheus-compatible query API, e.g.
	// http://victoriametrics:8428. Empty: dashboards show no charts.
	QueryURL string
}

// Cluster configures running several evrd nodes against the same database.
// Each user is served by one node; the others forward that user's web
// requests and IRC clients to it over the internal endpoints, which must be
// reachable between nodes only (never from the internet).
type Cluster struct {
	// NodeID names this node; unique per process (default: the hostname).
	NodeID string
	// InternalListen is the internal HTTP listen address, e.g. ":8099";
	// InternalURL is how other nodes reach it, e.g. "http://evrd-1:8099".
	InternalListen string
	InternalURL    string
	// InternalIRCListen / InternalIRCAddr are the same for forwarded IRC
	// clients, e.g. ":6699" and "evrd-1:6699".
	InternalIRCListen string
	InternalIRCAddr   string
	// Secret authenticates nodes to each other. Required when the internal
	// endpoints are on.
	Secret string
	// LeaseTTL is how long a dead node's users wait before moving (default
	// 20s). The same on every node.
	LeaseTTL time.Duration
}

// Outbound configures connections to IRC networks.
type Outbound struct {
	// BindHosts are the local addresses (or host names for them) users may
	// pick to connect from, like ZNC's BindHost list. Admins may set any.
	BindHosts []string
	// ConnectRate is the most connects per second to one server host (0 =
	// unlimited), so failovers and netsplit recoveries reconnect gradually.
	ConnectRate float64
	// PreferIPv6 tries a server's IPv6 addresses before its IPv4 ones.
	PreferIPv6 bool
	// Bind lists source addresses to spread users over; Prefix6 gives each
	// user an IPv6 address of their own. Per node (EVRD_UPSTREAM_BIND,
	// EVRD_UPSTREAM_PREFIX6).
	Bind    []netip.Addr
	Prefix6 netip.Prefix
}

// Enabled reports whether the internal endpoints are configured.
func (c Cluster) Enabled() bool { return c.InternalListen != "" }

// Auth configures sign-in.
type Auth struct {
	// TrustedProxies are the proxies whose X-Forwarded-For is believed (nil:
	// the local host only). Set in the file or environment only.
	TrustedProxies []netip.Prefix
	// PasswordLogin allows signing in to the web with a local password.
	PasswordLogin bool
	// SessionTTL is how long a web session lasts.
	SessionTTL time.Duration
	// CookieSecure marks the session cookie Secure (HTTPS only). Turn it off
	// only for plain-HTTP local development.
	CookieSecure bool

	// OIDC sign-in (Logto, or any OpenID Connect provider). Enabled when
	// Issuer is set. SAML and social logins are configured in the provider.
	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	// OIDCLabel names the provider on the sign-in button.
	OIDCLabel string
	// OIDCAutoCreate creates an evrd account on first sign-in.
	OIDCAutoCreate bool
	// OIDCLinkExisting links a first-time SSO user to an existing local
	// account with the same username. Off by default: only turn it on when
	// usernames in the provider are known to belong to the same people.
	OIDCLinkExisting bool
	// OIDCAdminRole, when set, makes users holding that provider role evrd
	// admins (and demotes them when they lose it), synced at each sign-in.
	OIDCAdminRole string
	// OIDCRolesClaim is the ID-token claim the roles are in: "roles"
	// (Logto), "groups" (authentik), or a dotted path (Keycloak's
	// "realm_access.roles"). OIDCScopes are extra scopes to ask for,
	// space-separated; empty asks for "roles" when OIDCAdminRole is set.
	OIDCRolesClaim string
	OIDCScopes     string
	// SSOIRCPassword is how an SSO account's provider password is checked
	// when an IRC client signs in with it: "off", "password_grant" (OAuth2's
	// resource-owner password grant at the OIDC provider), "ldap" (binding
	// to the directory as the user) or "logto" (Logto's Management API).
	SSOIRCPassword string
	// password_grant: the client to ask as (empty: oidc_client_id and its
	// secret), and what the provider knows the user by: "username" or
	// "email".
	SSOPasswordClientID     string
	SSOPasswordClientSecret string
	SSOPasswordLogin        string
	// ldap: the server (ldaps://, or ldap:// with StartTLS unless
	// LDAPInsecure), and either LDAPUserDN, a DN with {username} in it, or a
	// search for the user (LDAPBindDN/LDAPBindPassword, LDAPBaseDN,
	// LDAPUserFilter with {username}). LDAPLogin is what {username} is:
	// the evrd "username", or the account's SSO "subject".
	LDAPURL          string
	LDAPInsecure     bool
	LDAPUserDN       string
	LDAPBindDN       string
	LDAPBindPassword string
	LDAPBaseDN       string
	LDAPUserFilter   string
	LDAPLogin        string
	// logto: a machine-to-machine app with access to the Management API
	// (LogtoM2MResource is the API's indicator; empty derives it from the
	// issuer).
	LogtoM2MClientID     string
	LogtoM2MClientSecret string
	LogtoM2MResource     string

	// IRCMFA is when IRC sign-ins need a second factor: "off", "optional"
	// (each user's choice) or "required" (everyone's, whatever they chose).
	// IRCMFAClientPasswords asks for it with IRC client passwords too.
	IRCMFA                string
	IRCMFAClientPasswords bool
	// IRCLinkSignIn sends an IRC client that comes without a password it
	// can use a link to allow it on the website (it needs public_url).
	// IRCRememberDays is how long a device remembered there keeps working.
	IRCLinkSignIn   bool
	IRCRememberDays int
	// ZNCPasswordDays is how long a ZNC password an account was made with
	// (Admin → Users → Import from ZNC) keeps working if it's never used.
	ZNCPasswordDays int

	// WebChatOrigins are other sites' pages (https://chat.example.org) whose
	// web chat may sign users in here and use their bouncer: the sign-in
	// hand-off sends them back there with a token, and the API and chat
	// socket take it from them (internal/auth/webchat.go). Empty: none.
	WebChatOrigins []string
	// WebChatNetwork is the network (by name) the hand-off tells the web
	// chat to use when it doesn't ask for one. Empty: the user's only one.
	WebChatNetwork string
	// WebChatDays is how long a web chat's token lasts unused; each use
	// moves its end.
	WebChatDays int
}

// WebChatAllowed reports whether origin (an Origin header) is one of
// WebChatOrigins.
func (a Auth) WebChatAllowed(origin string) bool {
	o, err := ParseOrigin(origin)
	return err == nil && slices.Contains(a.WebChatOrigins, o)
}

// ParseOrigin checks that s is a page origin, scheme://host[:port] (http or
// https, nothing after the host), and returns it lower-cased.
func ParseOrigin(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("%q isn't an origin: want https://host or https://host:port", s)
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

// LinkSignIn reports whether IRC sign-in by link is on: irc_link_signin,
// with a public URL to link to.
func (c *Config) LinkSignIn() bool { return c.Auth.IRCLinkSignIn && c.PublicURL != "" }

// OIDCEnabled reports whether SSO sign-in is configured.
func (a Auth) OIDCEnabled() bool { return a.OIDCIssuer != "" }

// SSOPasswordsOverIRC reports whether SSO accounts may use their provider
// password in IRC clients: oidc_irc_password, with SSO and the Management
// API app set up.
func (a Auth) SSOPasswordsOverIRC() bool {
	if !a.OIDCEnabled() {
		return false
	}
	switch a.SSOIRCPassword {
	case "password_grant":
		return a.SSOPasswordClientID != "" || a.OIDCClientID != ""
	case "ldap":
		return a.LDAPURL != "" && (a.LDAPUserDN != "" || a.LDAPBaseDN != "")
	case "logto":
		return a.LogtoM2MClientID != "" && a.LogtoM2MClientSecret != ""
	}
	return false
}

// SSOPasswordMethods are the ways sso_irc_password can check a password.
var SSOPasswordMethods = []string{"off", "password_grant", "ldap", "logto"}

// Limits are the server-wide defaults; 0 means unlimited. A user's own
// override, set by an admin, wins.
type Limits struct {
	MaxNetworks  int
	MaxClients   int
	BacklogLines int
	// MaxPlayback is the most lines a buffer may play back to an IRC client
	// as it attaches (the user's and each buffer's playback setting).
	MaxPlayback int
}

// DefaultIRCSTS is how long clients keep to TLS (sts) by default: a day,
// so turning TLS off again strands clients for a day at most.
const DefaultIRCSTS = 24 * time.Hour

// Default returns a config with sensible defaults.
func Default() *Config {
	return &Config{
		Listen:  []string{"irc+insecure://127.0.0.1:6667"},
		DB:      "sqlite:evrd.db",
		History: "pebble:history",
		API:     ":8098",
		IRCHost: "localhost",
		IRCSTS:  DefaultIRCSTS,
		Auth: Auth{
			PasswordLogin:    true,
			SessionTTL:       30 * 24 * time.Hour,
			CookieSecure:     true,
			OIDCLabel:        "single sign-on",
			OIDCAutoCreate:   true,
			OIDCRolesClaim:   "roles",
			SSOIRCPassword:   "off",
			SSOPasswordLogin: "username",
			LDAPUserFilter:   "(uid={username})",
			LDAPLogin:        "username",
			IRCMFA:           "optional",
			IRCLinkSignIn:    true,
			IRCRememberDays:  30,
			ZNCPasswordDays:  90,
			WebChatDays:      30,
		},
		Limits:            Limits{MaxNetworks: 0, MaxClients: 0, BacklogLines: 2000, MaxPlayback: 500},
		Outbound:          Outbound{ConnectRate: 5, PreferIPv6: true},
		ClientPingTimeout: 60 * time.Second,
		Metrics:           Metrics{Interval: 15 * time.Second},
		Managed:           defaultManaged(),

		NetworkDirectory: DefaultNetworkDirectory,
		UpdateCheck:      DefaultUpdateCheck,
		SelfUpdate:       true,
		UpdateDir:        DefaultUpdateDir,
		WebPush: WebPush{
			Enabled: true, Delay: 20 * time.Second, MaxSubscriptions: 8,
			Expiration: 30 * 24 * time.Hour, KeyFile: DefaultVAPIDKeyFile,
		},
		fromFile: map[string]bool{},
	}
}

// Load reads a simple "directive value" config file. Blank lines and lines
// starting with '#' are ignored. See ApplyEnv for environment overrides.
func Load(path string) (*Config, error) {
	cfg, err := LoadFile(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.ApplyEnv(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadFile reads a config file without environment overrides, remembering
// its path and which directives it set (see WithSettings).
func LoadFile(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg := Default()
	cfg.Listen = nil
	cfg.Path = path

	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		key, val, _ := strings.Cut(text, " ")
		val, _ = splitComment(val)
		if err := cfg.set(key, val); err != nil {
			return nil, fmt.Errorf("%s:%d: %s: %w", path, line, key, err)
		}
		cfg.fromFile[key] = true
	}
	if len(cfg.Listen) == 0 {
		cfg.Listen = Default().Listen
	}
	return cfg, sc.Err()
}

// splitComment splits "value   # comment" into the value and the comment
// (with its leading space). A # only starts a comment after whitespace, so
// values like "#chan" or "pa#ss" are kept.
func splitComment(val string) (string, string) {
	for i := 1; i < len(val); i++ {
		if val[i] == '#' && (val[i-1] == ' ' || val[i-1] == '\t') {
			j := i - 1
			for j > 0 && (val[j-1] == ' ' || val[j-1] == '\t') {
				j--
			}
			return strings.TrimSpace(val[:j]), val[j:]
		}
	}
	return strings.TrimSpace(val), ""
}

func (c *Config) addBind(val string) error {
	for _, f := range strings.Fields(val) {
		a, err := netip.ParseAddr(f)
		if err != nil {
			return err
		}
		c.Outbound.Bind = append(c.Outbound.Bind, a)
	}
	return nil
}

// ApplyEnv applies settings that may come from the environment: secrets, and
// the per-node cluster and outbound settings, so several nodes can share one
// config file. It returns the first malformed value.
func (c *Config) ApplyEnv() error {
	if v := os.Getenv("EVRD_UPSTREAM_BIND"); v != "" {
		c.Outbound.Bind = nil
		if err := c.addBind(v); err != nil {
			return fmt.Errorf("EVRD_UPSTREAM_BIND: %w", err)
		}
	}
	if v := os.Getenv("EVRD_TRUSTED_PROXIES"); v != "" {
		ps, err := realip.ParsePrefixes(strings.Fields(v))
		if err != nil {
			return fmt.Errorf("EVRD_TRUSTED_PROXIES: %w", err)
		}
		c.Auth.TrustedProxies = ps
	}
	if v := os.Getenv("EVRD_NETWORK_DIRECTORY"); v != "" {
		c.NetworkDirectory = directorySource(v)
	}
	if v := os.Getenv("EVRD_UPDATE_CHECK"); v != "" {
		c.UpdateCheck = directorySource(v)
	}
	if v := os.Getenv("EVRD_SELF_UPDATE"); v != "" {
		on, err := parseBool(v)
		if err != nil {
			return fmt.Errorf("EVRD_SELF_UPDATE: %w", err)
		}
		c.SelfUpdate = on
	}
	if v := os.Getenv("EVRD_UPDATE_DIR"); v != "" {
		c.UpdateDir = v
	}
	if v := os.Getenv("EVRD_WEBPUSH"); v != "" {
		on, err := parseBool(v)
		if err != nil {
			return fmt.Errorf("EVRD_WEBPUSH: %w", err)
		}
		c.WebPush.Enabled = on
	}
	if v := os.Getenv("EVRD_WEBPUSH_VAPID_KEY"); v != "" {
		c.WebPush.KeyFile = v
	}
	if v := os.Getenv("EVRD_IDENT_FILE"); v != "" {
		c.IdentFile = v
	}
	if v := os.Getenv("EVRD_UPSTREAM_PREFIX6"); v != "" {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return fmt.Errorf("EVRD_UPSTREAM_PREFIX6: %w", err)
		}
		c.Outbound.Prefix6 = p
	}
	for env, dst := range map[string]*string{
		"EVRD_DB":                             &c.DB,
		"EVRD_HISTORY":                        &c.History,
		"EVRD_OIDC_CLIENT_SECRET":             &c.Auth.OIDCClientSecret,
		"EVRD_LOGTO_M2M_CLIENT_SECRET":        &c.Auth.LogtoM2MClientSecret,
		"EVRD_SSO_PASSWORD_CLIENT_SECRET":     &c.Auth.SSOPasswordClientSecret,
		"EVRD_LDAP_BIND_PASSWORD":             &c.Auth.LDAPBindPassword,
		"EVRD_CLUSTER_SECRET":                 &c.Cluster.Secret,
		"EVRD_SECRET_KEY":                     &c.Secrets.Key,
		"EVRD_SECRET_KEY_FILE":                &c.Secrets.KeyFile,
		"EVRD_PROVISION_TOKEN":                &c.ProvisionToken,
		"EVRD_MANAGED_TOKEN":                  &c.Managed.Token,
		"EVRD_MANAGED_WEBIRC_PASSWORD":        &c.Managed.WebIRCPassword,
		"EVRD_MANAGED_SERVER_PASSWORD":        &c.Managed.ServerPassword,
		"EVRD_MANAGED_CLIENT_WEBIRC_PASSWORD": &c.Managed.ClientWebIRCPassword,
		"EVRD_LINKS_SOCKET":                   &c.LinksSocket,
		"EVRD_IDENTD_LISTEN":                  &c.IdentdListen,
		"EVRD_NODE_ID":                        &c.Cluster.NodeID,
		"EVRD_INTERNAL_URL":                   &c.Cluster.InternalURL,
		"EVRD_INTERNAL_IRC_ADDR":              &c.Cluster.InternalIRCAddr,
		// the standard OpenTelemetry variable
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": &c.Metrics.OTLPEndpoint,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":  &c.Metrics.TracesEndpoint,
		"EVRD_METRICS_URL":                    &c.Metrics.QueryURL,
	} {
		if v := os.Getenv(env); v != "" {
			*dst = v
		}
	}
	return nil
}

func (c *Config) set(key, val string) error {
	if ok, err := c.setManaged(key, val); ok {
		return err
	}
	var err error
	switch key {
	case "listen":
		c.Listen = append(c.Listen, val)
	case "db":
		c.DB = val
	case "history":
		c.History = val
	case "history_dir": // older name for a Pebble directory
		c.History = "pebble:" + val
	case "api":
		c.API = val
	case "tls_cert":
		c.TLSCert = val
	case "tls_key":
		c.TLSKey = val
	case "tls":
		switch val {
		case "files", "acme", "selfsigned":
			c.TLS.Source = val
		default:
			err = errors.New("files, acme or selfsigned")
		}
	case "acme_email":
		c.TLS.ACMEEmail = val
	case "acme_hosts": // several per line
		c.TLS.ACMEHosts = append(c.TLS.ACMEHosts, strings.Fields(val)...)
	case "acme_ca":
		c.TLS.ACMECA = val
	case "https_listen":
		c.HTTPSListen = val
	case "http_listen":
		c.HTTPListen = val
	case "links_socket":
		c.LinksSocket = val
	case "hold_clients":
		var on bool
		on, err = parseBool(val)
		c.KeepClientsOut = !on
	case "provision_token":
		c.ProvisionToken = val
	case "web_root":
		c.WebRoot = val
	case "chroot":
		c.Chroot = val
	case "user":
		c.User = val
	case "public_url":
		c.PublicURL = strings.TrimRight(val, "/")
	case "irc_host":
		c.IRCHost = val
	case "irc_sts":
		if on, berr := parseBool(val); berr == nil {
			c.IRCSTS = 0
			if on {
				c.IRCSTS = DefaultIRCSTS
			}
		} else if c.IRCSTS, err = time.ParseDuration(val); err == nil && c.IRCSTS < 0 {
			err = fmt.Errorf("irc_sts must be a duration (e.g. 24h) or off")
		}
	case "password_login":
		c.Auth.PasswordLogin, err = parseBool(val)
	case "session_ttl":
		c.Auth.SessionTTL, err = time.ParseDuration(val)
	case "client_ping_timeout":
		c.ClientPingTimeout, err = time.ParseDuration(val)
	case "trusted_proxies": // repeatable, or several per line
		var ps []netip.Prefix
		if ps, err = realip.ParsePrefixes(strings.Fields(val)); err == nil {
			c.Auth.TrustedProxies = append(c.Auth.TrustedProxies, ps...)
		}
	case "cookie_secure":
		c.Auth.CookieSecure, err = parseBool(val)
	case "oidc_issuer":
		c.Auth.OIDCIssuer = val
	case "oidc_client_id":
		c.Auth.OIDCClientID = val
	case "oidc_client_secret":
		c.Auth.OIDCClientSecret = val
	case "oidc_label":
		c.Auth.OIDCLabel = val
	case "oidc_auto_create":
		c.Auth.OIDCAutoCreate, err = parseBool(val)
	case "oidc_link_existing":
		c.Auth.OIDCLinkExisting, err = parseBool(val)
	case "oidc_admin_role":
		c.Auth.OIDCAdminRole = val
	case "oidc_roles_claim":
		c.Auth.OIDCRolesClaim = val
	case "oidc_scopes":
		c.Auth.OIDCScopes = val
	case "sso_irc_password":
		c.Auth.SSOIRCPassword, err = oneOf(val, SSOPasswordMethods...)
	case "sso_password_client_id":
		c.Auth.SSOPasswordClientID = val
	case "sso_password_client_secret":
		c.Auth.SSOPasswordClientSecret = val
	case "sso_password_login":
		c.Auth.SSOPasswordLogin, err = oneOf(val, "username", "email")
	case "ldap_url":
		c.Auth.LDAPURL = val
	case "ldap_insecure":
		c.Auth.LDAPInsecure, err = parseBool(val)
	case "ldap_user_dn":
		c.Auth.LDAPUserDN = val
	case "ldap_bind_dn":
		c.Auth.LDAPBindDN = val
	case "ldap_bind_password":
		c.Auth.LDAPBindPassword = val
	case "ldap_base_dn":
		c.Auth.LDAPBaseDN = val
	case "ldap_user_filter":
		c.Auth.LDAPUserFilter = val
	case "ldap_login":
		c.Auth.LDAPLogin, err = oneOf(val, "username", "subject")
	case "irc_mfa":
		c.Auth.IRCMFA, err = oneOf(val, "off", "optional", "required")
	case "irc_mfa_client_passwords":
		c.Auth.IRCMFAClientPasswords, err = parseBool(val)
	case "irc_link_signin":
		c.Auth.IRCLinkSignIn, err = parseBool(val)
	case "irc_remember_days":
		c.Auth.IRCRememberDays, err = strconv.Atoi(val)
		if err == nil && (c.Auth.IRCRememberDays < 1 || c.Auth.IRCRememberDays > 365) {
			err = fmt.Errorf("want 1 to 365 days, got %d", c.Auth.IRCRememberDays)
		}
	case "znc_password_days":
		c.Auth.ZNCPasswordDays, err = strconv.Atoi(val)
		if err == nil && (c.Auth.ZNCPasswordDays < 1 || c.Auth.ZNCPasswordDays > 3650) {
			err = fmt.Errorf("want 1 to 3650 days, got %d", c.Auth.ZNCPasswordDays)
		}
	case "web_chat_origins": // repeatable, or several per line
		for _, f := range strings.Fields(val) {
			o, oerr := ParseOrigin(f)
			if oerr != nil {
				return oerr
			}
			if !slices.Contains(c.Auth.WebChatOrigins, o) {
				c.Auth.WebChatOrigins = append(c.Auth.WebChatOrigins, o)
			}
		}
	case "web_chat_network":
		c.Auth.WebChatNetwork = val
	case "web_chat_days":
		c.Auth.WebChatDays, err = strconv.Atoi(val)
		if err == nil && (c.Auth.WebChatDays < 1 || c.Auth.WebChatDays > 365) {
			err = fmt.Errorf("want 1 to 365 days, got %d", c.Auth.WebChatDays)
		}
	case "logto_m2m_client_id":
		c.Auth.LogtoM2MClientID = val
	case "logto_m2m_client_secret":
		c.Auth.LogtoM2MClientSecret = val
	case "logto_m2m_resource":
		c.Auth.LogtoM2MResource = val
	case "node_id":
		c.Cluster.NodeID = val
	case "internal_listen":
		c.Cluster.InternalListen = val
	case "internal_url":
		c.Cluster.InternalURL = strings.TrimRight(val, "/")
	case "internal_irc_listen":
		c.Cluster.InternalIRCListen = val
	case "internal_irc_addr":
		c.Cluster.InternalIRCAddr = val
	case "cluster_secret":
		c.Cluster.Secret = val
	case "cluster_lease":
		c.Cluster.LeaseTTL, err = time.ParseDuration(val)
	case "connect_rate":
		c.Outbound.ConnectRate, err = strconv.ParseFloat(val, 64)
	case "prefer_ipv6":
		c.Outbound.PreferIPv6, err = parseBool(val)
	case "network_directory":
		c.NetworkDirectory = directorySource(val)
	case "update_check":
		c.UpdateCheck = directorySource(val)
	case "self_update":
		c.SelfUpdate, err = parseBool(val)
	case "update_dir":
		c.UpdateDir = val
	case "ident_file":
		c.IdentFile = val
	case "identd_listen":
		c.IdentdListen = val
	case "modules_off": // repeatable, or several per line
		c.ModulesOff = append(c.ModulesOff, strings.Fields(val)...)
	case "bindhost": // repeatable, or several per line
		c.Outbound.BindHosts = append(c.Outbound.BindHosts, strings.Fields(val)...)
	case "settings_write_conf":
		c.WriteConf, err = parseBool(val)
	case "secret_key":
		c.Secrets.Key = val
	case "secret_key_file":
		c.Secrets.KeyFile = val
	case "secret_key_old":
		c.Secrets.Old = append(c.Secrets.Old, strings.Fields(val)...)
	case "upstream_bind":
		err = c.addBind(val)
	case "upstream_prefix6":
		c.Outbound.Prefix6, err = netip.ParsePrefix(val)
	case "otel_endpoint":
		c.Metrics.OTLPEndpoint = val
	case "otel_traces_endpoint":
		c.Metrics.TracesEndpoint = val
	case "otel_interval":
		c.Metrics.Interval, err = time.ParseDuration(val)
	case "metrics_url":
		c.Metrics.QueryURL = strings.TrimRight(val, "/")
	case "webpush":
		c.WebPush.Enabled, err = parseBool(val)
	case "webpush_delay":
		if c.WebPush.Delay, err = parseDays(val); err == nil && c.WebPush.Delay < 0 {
			err = errors.New("webpush_delay can't be negative")
		}
	case "webpush_subscriber":
		c.WebPush.Subscriber = val
	case "webpush_max_subscriptions":
		if c.WebPush.MaxSubscriptions, err = strconv.Atoi(val); err == nil && c.WebPush.MaxSubscriptions < 1 {
			err = errors.New("want at least 1")
		}
	case "webpush_expiration":
		if c.WebPush.Expiration, err = parseDays(val); err == nil && c.WebPush.Expiration < minPushExpiration {
			err = errors.New("webpush_expiration is too short (several days at least: 3d)")
		}
	case "webpush_vapid_key":
		c.WebPush.KeyFile = val
	case "max_networks":
		c.Limits.MaxNetworks, err = strconv.Atoi(val)
	case "max_clients":
		c.Limits.MaxClients, err = strconv.Atoi(val)
	case "backlog_lines":
		c.Limits.BacklogLines, err = strconv.Atoi(val)
	case "max_playback":
		c.Limits.MaxPlayback, err = strconv.Atoi(val)
	default:
		return fmt.Errorf("unknown directive")
	}
	return err
}

// DefaultNetworkDirectory is where the network directory is published (the
// evrd website).
const DefaultNetworkDirectory = "https://evrd.sh/api/networks/v1.json"

// DefaultUpdateCheck is where new releases are announced.
const DefaultUpdateCheck = "https://api.github.com/repos/4evrd/evrd/releases/latest"

// DefaultUpdateDir is where installed updates go, under the working
// directory.
const DefaultUpdateDir = "updates"

// directorySource reads a network_directory value: "off" (or "no", "none")
// turns it off, like leaving it empty.
func directorySource(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "no", "none":
		return ""
	}
	return strings.TrimSpace(v)
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "yes", "true", "on", "1":
		return true, nil
	case "no", "false", "off", "0":
		return false, nil
	}
	return false, fmt.Errorf("want yes or no, got %q", v)
}

// oneOf is v if it's one of the choices.
func oneOf(v string, choices ...string) (string, error) {
	if slices.Contains(choices, v) {
		return v, nil
	}
	return "", fmt.Errorf("want one of %s, got %q", strings.Join(choices, ", "), v)
}

// Jail rewrites the local paths (an SQLite db, a Pebble history, web_root)
// as seen from inside Chroot: /var/evrd/data/evrd.db becomes /data/evrd.db.
// They must be absolute and under Chroot.
// InChroot is path as seen from inside Chroot, when it's under it
// (/var/evrd/etc/tls/x.crt → /etc/tls/x.crt).
func (c *Config) InChroot(path string) (string, bool) {
	if c.Chroot == "" || !filepath.IsAbs(path) {
		return path, false
	}
	rel, err := filepath.Rel(filepath.Clean(c.Chroot), filepath.Clean(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return path, false
	}
	return filepath.Join("/", rel), true
}

func (c *Config) Jail() error {
	if c.Chroot == "" {
		return nil
	}
	root := filepath.Clean(c.Chroot)
	inside := func(name, p string) (string, error) {
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("%s %s: with chroot, use an absolute path under %s", name, p, root)
		}
		rel, err := filepath.Rel(root, filepath.Clean(p))
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return "", fmt.Errorf("%s %s: not under the chroot %s", name, p, root)
		}
		return filepath.Join("/", rel), nil
	}
	for _, d := range []struct {
		name, scheme string
		dst          *string
	}{{"db", "sqlite:", &c.DB}, {"history", "pebble:", &c.History}, {"web_root", "", &c.WebRoot}} {
		v := *d.dst
		if v == "" || strings.Contains(v, "://") {
			continue // a database server: not a path
		}
		v = strings.TrimPrefix(v, d.scheme)
		path, query, _ := strings.Cut(v, "?")
		p, err := inside(d.name, path)
		if err != nil {
			return err
		}
		if query != "" {
			p += "?" + query
		}
		*d.dst = d.scheme + p
	}
	return nil
}
