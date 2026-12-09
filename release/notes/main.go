package main

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	repo := flag.String("repo", "", "OWNER/NAME of the GitHub repository, for links")
	from := flag.String("from", "", "the previous release tag; empty finds it from -to")
	to := flag.String("to", "", "the tag being released, for the compare link")
	rev := flag.String("rev", "HEAD", "the revision the notes end at")
	flag.Parse()

	if *from == "" && *to != "" {
		prev, err := previousTag(*to, *rev)
		if err != nil {
			fmt.Fprintln(os.Stderr, "notes:", err)
			os.Exit(1)
		}
		*from = prev
	}
	fmt.Fprintf(os.Stderr, "notes: %s..%s\n", cmp.Or(*from, "<last 20>"), *rev)
	commits, err := log(*from, *rev)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notes:", err)
		os.Exit(1)
	}
	fmt.Print(render(*repo, *from, *to, commits))
}

// previousTag is the newest v* tag reachable from rev other than to: for a
// prerelease (a tag with "-"), any; for a release, the newest release, so a
// release's notes cover its prereleases too.
func previousTag(to, rev string) (string, error) {
	out, err := git("-c", "versionsort.suffix=-", "tag", "--merged", rev, "--list", "v*", "--sort=-v:refname")
	if err != nil {
		return "", err
	}
	pre := strings.Contains(to, "-")
	for tag := range strings.FieldsSeq(out) {
		if tag != to && (pre || !strings.Contains(tag, "-")) {
			return tag, nil
		}
	}
	return "", nil
}

func git(args ...string) (string, error) {
	var out, stderr bytes.Buffer
	cmd := exec.Command("git", args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out.String(), nil
}

// log reads the non-merge commits of from..rev, or the last 20 of rev
// without from.
func log(from, rev string) ([]commit, error) {
	args := []string{"log", "--no-merges", "--format=%H%x1f%s%x1f%b%x1e"}
	if from != "" {
		args = append(args, from+".."+rev)
	} else {
		args = append(args, "-n", "20", rev)
	}
	out, err := git(args...)
	if err != nil {
		return nil, err
	}
	var commits []commit
	for rec := range strings.SplitSeq(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x1f", 3)
		for len(f) < 3 {
			f = append(f, "")
		}
		commits = append(commits, parse(f[0], f[1], f[2]))
	}
	return commits, nil
}
