package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// maxSecretInput bounds a secret read from stdin.
const maxSecretInput = 64 << 10

// secretsEnv is what `mako secrets` reaches: the system's keychain, the
// configuration directory, and the terminal. A test gives its own.
type secretsEnv struct {
	keychain func() (keychain.Keychain, error)
	dir      string
	in       io.Reader
	out, err io.Writer
	// password reads a line from the terminal without echoing it; nil
	// when stdin is no terminal.
	password func() ([]byte, error)
}

func systemSecretsEnv() (secretsEnv, error) {
	dir, err := config.Dir()
	if err != nil {
		return secretsEnv{}, err
	}
	env := secretsEnv{keychain: keychain.System, dir: dir, in: os.Stdin, out: os.Stdout, err: os.Stderr}
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		env.password = func() ([]byte, error) { return term.ReadPassword(fd) }
	}
	return env, nil
}

const secretsUsage = `usage:
  mako secrets set <service> <account>   store a secret in the system's keychain, typed without echo or piped on stdin
  mako secrets rm <service> <account>    remove one stored with set
  mako secrets list                      list those stored with set, and their references
  mako secrets approve                   review and allow the commands a peer's sync changed`

// secretsCmd is `mako secrets`: the entries of the system's keychain
// that the configuration's keychain://<service>/<account> references
// read. It never prints a secret.
func secretsCmd(env secretsEnv, args []string) error {
	if len(args) == 0 {
		return errors.New(secretsUsage)
	}
	op, args := args[0], args[1:]
	entry := func() (secretref.Entry, error) {
		if len(args) != 2 || strings.TrimSpace(args[0]) == "" || args[1] == "" {
			return secretref.Entry{}, fmt.Errorf("mako secrets %s needs a service and an account", op)
		}
		e := secretref.Entry{Service: args[0], Account: args[1]}
		if secretref.Reserved(e.Service) {
			return secretref.Entry{}, fmt.Errorf("%q: %w", e.Service, secretref.ErrReserved)
		}
		if _, err := secretref.Parse(e.Ref()); err != nil {
			return secretref.Entry{}, err
		}
		return e, nil
	}
	index := secretref.OpenIndex(env.dir)
	switch op {
	case "set":
		e, err := entry()
		if err != nil {
			return err
		}
		value, err := readSecret(env, e)
		if err != nil {
			return err
		}
		kc, err := env.keychain()
		if err != nil {
			return fmt.Errorf("this node has no keychain to keep the secret in: %w", err)
		}
		if err := kc.Set(e.Service, e.Account, value); err != nil {
			return err
		}
		if err := index.Add(e); err != nil {
			return err
		}
		fmt.Fprintf(env.out, "stored in the %s; name it in an env of the configuration as\n  %s\n", kc.Name(), e.Ref())
		return nil
	case "rm":
		e, err := entry()
		if err != nil {
			return err
		}
		kc, err := env.keychain()
		if err != nil {
			return fmt.Errorf("this node has no keychain: %w", err)
		}
		listed, err := index.List()
		if err != nil {
			return err
		}
		if err := kc.Delete(e.Service, e.Account); err != nil {
			if !errors.Is(err, keychain.ErrNotFound) || !slices.Contains(listed, e) {
				if errors.Is(err, keychain.ErrNotFound) {
					return wrapNotFoundError(err)
				}
				return err
			}
		}
		return index.Remove(e)
	case "list", "ls":
		if len(args) != 0 {
			return errors.New("mako secrets list takes no arguments")
		}
		entries, err := index.List()
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Fprintln(env.out, "no secret was stored with mako secrets set")
			return nil
		}
		w := tabwriter.NewWriter(env.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "SERVICE\tACCOUNT\tREFERENCE")
		for _, e := range entries {
			fmt.Fprintf(w, "%s\t%s\t%s\n", protocol.PrintableLine(e.Service), protocol.PrintableLine(e.Account), protocol.PrintableLine(e.Ref()))
		}
		return w.Flush()
	case "approve":
		return approveSecretConsumers(env, args)
	}
	return fmt.Errorf("unknown secrets command %q\n%s", op, secretsUsage)
}

// readSecret reads the secret to store: typed at the terminal without
// echo, or the whole of stdin, its one final line break dropped. It is
// never an argument, which ps and the shell's history would show.
func readSecret(env secretsEnv, e secretref.Entry) (string, error) {
	var value []byte
	if env.password != nil {
		fmt.Fprintf(env.err, "Secret for %s / %s (not shown): ", protocol.PrintableLine(e.Service), protocol.PrintableLine(e.Account))
		b, err := env.password()
		fmt.Fprintln(env.err)
		if err != nil {
			return "", err
		}
		value = b
	} else {
		b, err := io.ReadAll(io.LimitReader(env.in, maxSecretInput+1))
		if err != nil {
			return "", err
		}
		if len(b) > maxSecretInput {
			return "", fmt.Errorf("the secret is larger than %d bytes", maxSecretInput)
		}
		text, _ := strings.CutSuffix(string(b), "\n")
		text, _ = strings.CutSuffix(text, "\r")
		value = []byte(text)
	}
	if len(value) == 0 {
		return "", errors.New("no secret was given")
	}
	return string(value), nil
}

// approveSecretConsumers shows the commands a peer's sync changed whose
// secret references this node then stopped reading, and allows them on
// the user's word. The window's settings show and allow the same
// (config.HeldSecretConsumers).
func approveSecretConsumers(env secretsEnv, args []string) error {
	if len(args) != 0 {
		return errors.New("mako secrets approve takes no arguments")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	grants := secretref.OpenGrants(env.dir)
	held, err := config.HeldSecretConsumers(grants, cfg)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		fmt.Fprintln(env.out, "nothing a sync changed waits to be approved")
		return nil
	}
	fmt.Fprintln(env.out, "A peer's sync changed what these commands run; they read no secret until allowed:")
	for _, h := range held {
		fmt.Fprintf(env.out, "\n  %s\n    command: %s\n    reads:   %s\n", protocol.PrintableLine(h.Key),
			protocol.PrintableLine(h.CommandLine()), protocol.PrintableLine(strings.Join(h.Vars(), ", ")))
	}
	fmt.Fprint(env.out, "\nLet these commands read their secret references? [y/N] ")
	line, _ := bufio.NewReader(env.in).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		fmt.Fprintln(env.out, "nothing approved")
		return nil
	}
	approved := 0
	var errs []error
	for _, h := range held {
		if err := h.Approve(grants); err != nil {
			errs = append(errs, err)
			continue
		}
		approved++
	}
	fmt.Fprintf(env.out, "approved %d\n", approved)
	return errors.Join(errs...)
}
