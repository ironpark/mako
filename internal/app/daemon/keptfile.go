package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// loadKept reads the file a store keeps at path and hands it to decode. Only
// a file that is not there means the store is empty, and then decode is not
// called: one that cannot be read is an error, for the store would be saved
// over it. One decode refuses is moved aside, to the path returned, so that
// the store can start empty and the user still has what it held.
func loadKept(path string, decode func(data []byte) error) (aside string, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	bad := decode(data)
	if bad == nil {
		return "", nil
	}
	aside = path + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000")
	if err := os.Rename(path, aside); err != nil {
		return "", fmt.Errorf("%s is damaged (%w) and could not be moved aside: %w", path, bad, err)
	}
	return aside, nil
}

// keptLoaded logs that loading a store moved a damaged file aside, if it
// did, and returns the error loading it gave.
func (d *Daemon) keptLoaded(aside string, err error) error {
	if aside != "" {
		d.log.Error("a damaged file was moved aside; starting without what it held", "kept", aside)
	}
	return err
}
