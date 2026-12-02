package secretseal

import (
	"crypto/ecdh"
	"encoding/hex"
	"testing"
)

// The Android app seals in Kotlin, with javax.crypto alone: its
// SecretSealTest seals this secret, with this client key and nonce, to
// these bytes. That they open here keeps the two in step.
func TestAndroidVectorOpens(t *testing.T) {
	const (
		daemonPriv = "525ef48dac33f1de83351774968054ab38d221c526bd46ac30fa02f576b53c5c"
		sealedHex  = "04d95aeb78007f47ecf3e8d620ff0790a6ac3b96b1233195cc023efe01c4d7754c5282adaf5eed31d4d0b47f83bd4e432d1383a46370b23acf515925c8e7fa14b3" +
			"6d616b6f2d6e6f6e63653132" +
			"024d89196d633e4bfeb9986e4a5696f1d19113f6216b0c8a4747096037a73b5f5f44a56d"
	)
	raw, _ := hex.DecodeString(daemonPriv)
	key, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := hex.DecodeString(sealedHex)
	got, err := Open(key, "893434dbda012e19", "ap_1", sealed)
	if err != nil || string(got) != "hunter2 $HOME\n비밀" {
		t.Fatalf("opened %q, %v", got, err)
	}
}
