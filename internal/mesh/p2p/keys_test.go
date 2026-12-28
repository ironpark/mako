package p2p

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// A certificate is good for as long as hosts sign them for, give or take
// their clocks, and no longer, whoever signed it.
func TestACertificateHoldsNoLongerThanOneMay(t *testing.T) {
	t.Parallel()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	id := PeerID("peer.b32.i2p")
	for _, c := range []struct {
		name string
		life time.Duration
		ok   bool
	}{
		{"as signed", certLife, true},
		{"signed by a clock running ahead", certLife + certSkew/2, true},
		{"for longer", certLife + 2*certSkew, false},
		{"for decades", 73 * 365 * 24 * time.Hour, false},
		{"run out", -time.Minute, false},
	} {
		expires := time.Now().Add(c.life).Unix()
		sig, err := signer.Sign(rand.Reader, certData(id, expires))
		if err != nil {
			t.Fatal(err)
		}
		cert := &Cert{Owner: signer.PublicKey().Marshal(), Sig: ssh.Marshal(sig), Expires: expires}
		if _, err := cert.Verify(id); (err == nil) != c.ok {
			t.Errorf("a certificate good %s: %v, want ok %v", c.name, err, c.ok)
		}
	}
}
