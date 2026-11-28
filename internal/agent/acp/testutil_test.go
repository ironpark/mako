package acp

import (
	"bytes"
	"os"
	"testing"
)

func osReadLines(t *testing.T, path string) ([][]byte, error) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return bytes.Split(bytes.TrimRight(b, "\n"), []byte("\n")), nil
}
