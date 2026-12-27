package p2p

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"gosuda.org/ivnp"

	"github.com/ironpark/mako/pkg/fsutil"
)

// Who a host lets in is a matter of keys, written as OpenSSH writes them.
// Every host has a key of its own, bound to its IVNP destination identity, and
// may be vouched for by an SSH key of its owner's: a certificate, signed with
// that key, that the peer ID is the owner's for a while. A host lets in a
// peer whose own key, or whose owner's, is in its authorized_keys file, or
// whose owner's key is in the user's own ~/.ssh/authorized_keys, or whose
// owner is its own.

// AuthorizedKeysFile holds the keys a host lets in, in its configuration
// directory, in the format of OpenSSH's authorized_keys.
const AuthorizedKeysFile = "authorized_keys"

// keyFile holds the host's IVNP destination identity in the configuration directory.
const keyFile = "ivnp.key"

// PeerID is a node's canonical IVNP destination address (<52 base32 chars>.b32.i2p).
type PeerID string

// String returns the canonical lowercase .b32.i2p address.
func (id PeerID) String() string { return string(id) }

// ParsePeerID validates raw as a canonical IVNP .b32.i2p peer identity.
func ParsePeerID(raw string) (PeerID, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasSuffix(s, ".b32.i2p") || len(s) != 52+len(".b32.i2p") {
		return "", fmt.Errorf("p2p: invalid IVNP peer ID %q", raw)
	}
	if _, err := ivnp.ParseAddr(s + ":0"); err != nil {
		return "", fmt.Errorf("p2p: invalid IVNP peer ID %q: %w", raw, err)
	}
	return PeerID(s), nil
}

// ParsePeerSpec parses either a canonical .b32.i2p peer ID or a pinned
// "<b32>.b32.i2p@<host:port>" entry carrying a LAN/Tailscale probe hint.
func ParsePeerSpec(raw string) (PeerID, string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	idPart, hint, hasHint := strings.Cut(s, "@")
	id, err := ParsePeerID(idPart)
	if err != nil {
		return "", "", false
	}
	if !hasHint {
		return id, "", true
	}
	hint = strings.TrimSpace(hint)
	if hint == "" {
		return id, "", true
	}
	if _, _, err := net.SplitHostPort(hint); err != nil {
		return id, "", true
	}
	return id, hint, true
}

// IsLegacyMultiaddr reports whether raw looks like a retired libp2p multiaddr
// entry (for example "/ip4/.../p2p/12D3KooW...").
func IsLegacyMultiaddr(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "/") || strings.Contains(s, "/p2p/")
}

// Keys are the keys a host lets in, read again from their file when it
// changes.
type Keys struct {
	path string
	// readOnly is the user's own SSH file, which mako reads and does not
	// edit: its keys that have options, whose limits a mako link cannot
	// keep, are left out.
	readOnly bool

	mu     sync.Mutex
	loaded bool
	stat   fileStamp
	keys   []AuthorizedKey
	set    map[string]bool // the keys, in SSH wire format
}

// AuthorizedKey is one key in the file.
type AuthorizedKey struct {
	Key     ssh.PublicKey
	Comment string
}

// fileStamp tells a file changed.
type fileStamp struct {
	mod  time.Time
	size int64
}

// NewKeys reads the keys of the authorized_keys file in dir, which need not
// exist yet.
func NewKeys(dir string) *Keys {
	k := &Keys{path: filepath.Join(dir, AuthorizedKeysFile)}
	k.reload()
	return k
}

// NewSSHKeys reads the keys of the user's own SSH authorized_keys file at
// path, those without options, which mako reads and does not edit. Empty
// path has none.
func NewSSHKeys(path string) *Keys {
	k := &Keys{path: path, readOnly: true}
	k.reload()
	return k
}

// ErrReadOnly is a change to the keys of a file mako does not edit.
var ErrReadOnly = errors.New("p2p: mako does not edit the file that lets the key in")

// Path is the file the keys are read from.
func (k *Keys) Path() string { return k.path }

// ReadOnly reports whether the keys are of a file mako does not edit.
func (k *Keys) ReadOnly() bool { return k.readOnly }

// reload reads the file again if it changed, as edited by hand, and
// reports whether it did.
func (k *Keys) reload() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.read()
}

// read reads the file if it changed since it was last read, and reports
// whether it did. k.mu is held.
func (k *Keys) read() bool {
	var stamp fileStamp
	info, statErr := os.Stat(k.path)
	if statErr == nil {
		stamp = fileStamp{info.ModTime(), info.Size()}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		// Retain existing keys on transient stat errors (e.g., Windows lock/AV).
		if k.loaded {
			return false
		}
		return false
	}
	if k.loaded && stamp == k.stat {
		return false
	}
	var data []byte
	if statErr == nil {
		var readErr error
		data, readErr = os.ReadFile(k.path)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			// Retain previous keys and stamp so a transient read error cannot revoke peers.
			return false
		}
		if errors.Is(readErr, os.ErrNotExist) {
			stamp = fileStamp{}
		}
	}
	k.loaded, k.stat = true, stamp
	k.keys = parseAuthorizedKeys(data, k.readOnly)
	k.set = make(map[string]bool, len(k.keys))
	for _, a := range k.keys {
		k.set[string(a.Key.Marshal())] = true
	}
	return true
}

// parseAuthorizedKeys reads the keys of an authorized_keys file, leaving
// out lines it cannot read and those whose options restrict the key to a
// command, which a mako link cannot honour; plain leaves out every line
// with options.
func parseAuthorizedKeys(data []byte, plain bool) []AuthorizedKey {
	var keys []AuthorizedKey
	for len(data) > 0 {
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		key, comment, options, _, err := ssh.ParseAuthorizedKey(line)
		if err != nil {
			continue
		}
		if restricted(options) || plain && len(options) > 0 {
			continue
		}
		keys = append(keys, AuthorizedKey{Key: key, Comment: comment})
	}
	return keys
}

func restricted(options []string) bool {
	for _, o := range options {
		if strings.HasPrefix(o, "command=") || o == "restrict" {
			return true
		}
	}
	return false
}

// Has reports whether key is let in.
func (k *Keys) Has(key ssh.PublicKey) bool {
	if key == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.set[string(key.Marshal())]
}

// List is the keys let in.
func (k *Keys) List() []AuthorizedKey {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]AuthorizedKey(nil), k.keys...)
}

// KeyLine is key as an authorized_keys line has it, with comment on one
// line.
func KeyLine(key ssh.PublicKey, comment string) string {
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if comment = strings.Join(strings.Fields(comment), " "); comment != "" {
		line += " " + comment
	}
	return line
}

// Add lets key in, with comment, unless it is already.
func (k *Keys) Add(key ssh.PublicKey, comment string) error {
	if k.readOnly {
		return ErrReadOnly
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.read()
	if k.set[string(key.Marshal())] {
		return nil
	}
	line := KeyLine(key, comment)
	if err := os.MkdirAll(filepath.Dir(k.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(k.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	// A file whose last line has no end gets one first.
	if info, err := f.Stat(); err == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if r, err := os.Open(k.path); err == nil {
			_, _ = r.ReadAt(last, info.Size()-1)
			r.Close()
		}
		if last[0] != '\n' {
			line = "\n" + line
		}
	}
	_, err = f.WriteString(line + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	k.loaded = false
	k.read()
	return err
}

// Remove takes out the key whose fingerprint is given, keeping the file's
// other lines as they are, and reports whether it was there. Of keys mako
// does not edit, one there is ErrReadOnly.
func (k *Keys) Remove(fingerprint string) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.readOnly {
		for _, a := range k.keys {
			if ssh.FingerprintSHA256(a.Key) == fingerprint {
				return true, ErrReadOnly
			}
		}
		return false, nil
	}
	data, err := os.ReadFile(k.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var out bytes.Buffer
	found := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil && ssh.FingerprintSHA256(key) == fingerprint {
			found = true
			continue
		}
		out.WriteString(line + "\n")
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	err = fsutil.WriteMode(k.path, out.Bytes(), 0o600)
	k.loaded = false
	k.read()
	return true, err
}

// ParseKey reads one key as an authorized_keys line has it, with its
// comment.
func ParseKey(line string) (ssh.PublicKey, string, error) {
	key, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, "", fmt.Errorf("not a public key: %w", err)
	}
	return key, comment, nil
}

// ed25519SSHKey converts an Ed25519 signing public key into SSH wire format.
func ed25519SSHKey(pub ed25519.PublicKey) (ssh.PublicKey, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("p2p: invalid Ed25519 public key length %d", len(pub))
	}
	return ssh.NewPublicKey(pub)
}

// destinationSSHKey extracts an Ed25519 SSH public key from raw IVNP destination bytes.
func destinationSSHKey(raw []byte) (ssh.PublicKey, error) {
	pub, err := ivnp.ParseDestinationPublicKey(raw)
	if err != nil {
		return nil, err
	}
	return ed25519SSHKey(pub)
}

// loadOrCreateIdentity reads MAKO_HOME/ivnp.key or generates and persists a
// fresh Proposal 144 IVNP identity when absent. An empty dir creates an
// ephemeral in-memory identity.
func loadOrCreateIdentity(dir string) (*ivnp.Identity, error) {
	if dir == "" {
		return ivnp.GenerateIdentity()
	}
	path := filepath.Join(dir, keyFile)
	if data, err := os.ReadFile(path); err == nil {
		defer clear(data)
		return ivnp.ImportIdentity(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	id, err := ivnp.GenerateIdentity()
	if err != nil {
		return nil, err
	}
	exported, err := ivnp.ExportIdentity(id)
	if err != nil {
		id.ReleaseSensitive()
		return nil, err
	}
	defer clear(exported)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		id.ReleaseSensitive()
		return nil, err
	}
	if err := fsutil.WriteMode(path, exported, 0o600); err != nil {
		id.ReleaseSensitive()
		return nil, err
	}
	return id, nil
}

// Cert is an owner's word that a peer ID is theirs until Expires: the
// owner's SSH public key, and its signature over the two.
type Cert struct {
	Owner   []byte `json:"owner"` // SSH wire format
	Sig     []byte `json:"sig"`   // ssh.Signature, SSH wire format
	Expires int64  `json:"expires"`
}

// certLife is how long a certificate holds, certRenew how long before its
// end a host signs a new one, and certSkew how far ahead of this host's
// clock the signer's may run.
const (
	certLife  = 30 * 24 * time.Hour
	certRenew = 7 * 24 * time.Hour
	certSkew  = 24 * time.Hour
)

func certData(id PeerID, expires int64) []byte {
	return []byte("mako-node-cert/1\x00" + id.String() + "\x00" + strconv.FormatInt(expires, 10))
}

// SignCert vouches for id with signer, for certLife.
func SignCert(signer ssh.Signer, id PeerID) (*Cert, error) {
	expires := time.Now().Add(certLife).Unix()
	sig, err := signer.Sign(rand.Reader, certData(id, expires))
	if err != nil {
		return nil, err
	}
	return &Cert{Owner: signer.PublicKey().Marshal(), Sig: ssh.Marshal(sig), Expires: expires}, nil
}

// Verify returns the owner who vouches for id, if the certificate is
// theirs, for id, and still holds. One good for longer than a host signs
// them for is refused: whoever could use the owner's key for a moment would
// otherwise be let in for good.
func (c *Cert) Verify(id PeerID) (ssh.PublicKey, error) {
	if c == nil {
		return nil, errors.New("p2p: no certificate")
	}
	now := time.Now()
	if now.Unix() > c.Expires {
		return nil, errors.New("p2p: the certificate has expired")
	}
	if c.Expires > now.Add(certLife+certSkew).Unix() {
		return nil, errors.New("p2p: the certificate holds for longer than one may")
	}
	owner, err := ssh.ParsePublicKey(c.Owner)
	if err != nil {
		return nil, err
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(c.Sig, &sig); err != nil {
		return nil, err
	}
	if err := owner.Verify(certData(id, c.Expires), &sig); err != nil {
		return nil, err
	}
	return owner, nil
}

type agentSigner struct {
	ssh.Signer
	conn io.Closer
	once sync.Once
	err  error
}

func (a *agentSigner) Close() error {
	a.once.Do(func() {
		if a.conn != nil {
			a.err = a.conn.Close()
		}
	})
	return a.err
}

// LoadSigner finds the private half of the SSH public key at pubPath: in
// the SSH agent, or else in the file beside it without the .pub, which
// must not have a passphrase.
func LoadSigner(pubPath string) (ssh.Signer, error) {
	return LoadSignerWithAgentSock(pubPath, os.Getenv("SSH_AUTH_SOCK"))
}

// LoadSignerWithAgentSock finds the private half of the SSH public key at
// pubPath using authSock (when non-empty and not a Mako proxy socket), falling
// back to the private key file beside pubPath.
func LoadSignerWithAgentSock(pubPath, authSock string) (ssh.Signer, error) {
	data, err := os.ReadFile(pubPath)
	if err != nil {
		return nil, err
	}
	pub, _, err := ParseKey(string(data))
	if err != nil {
		return nil, err
	}
	if conn, err := dialSSHAgentAt(authSock); err == nil {
		signers, _ := agent.NewClient(conn).Signers()
		for _, s := range signers {
			if sameKey(s.PublicKey(), pub) {
				// The agent's connection stays open for the signer until closed.
				return &agentSigner{Signer: s, conn: conn}, nil
			}
		}
		conn.Close()
	}
	priv, err := os.ReadFile(strings.TrimSuffix(pubPath, ".pub"))
	if err != nil {
		return nil, fmt.Errorf("%s is not in the SSH agent, and its private key cannot be read: %w", pubPath, err)
	}
	defer clear(priv)
	signer, err := ssh.ParsePrivateKey(priv)
	if err != nil {
		if _, ok := errors.AsType[*ssh.PassphraseMissingError](err); ok {
			return nil, fmt.Errorf("%s has a passphrase; add it to the SSH agent", strings.TrimSuffix(pubPath, ".pub"))
		}
		return nil, err
	}
	if !sameKey(signer.PublicKey(), pub) {
		return nil, fmt.Errorf("%s is not the private half of %s", strings.TrimSuffix(pubPath, ".pub"), pubPath)
	}
	return signer, nil
}
