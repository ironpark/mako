package main

import (
	"context"
	"fmt"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/agent/lifecycle"
	"github.com/ironpark/mako/internal/agent/repotrust"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// repoHooksNotice says, for an agent's session in a repository whose
// .mako/hooks.toml the user does not trust as it reads, that its hooks do
// not run, and the command that trusts it on the session's node; "" for
// any other, a shell's that runs no hooks among them, or when the node
// cannot say.
func repoHooksNotice(ctx context.Context, ask repoTrustAsker, nodeID string, info *protocol.SessionInfo) string {
	if info.GetRepo() == "" || info.GetAgent() == agentspec.ShellName {
		return ""
	}
	file := lifecycle.ProjectFileIn(info.GetRepo())
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	shown, err := ask(ctx, &protocol.RepoTrust{NodeId: nodeID, Path: file})
	if err != nil || len(shown.GetFiles()) != 1 || shown.GetFiles()[0].GetTrusted() {
		return ""
	}
	return fmt.Sprintf("[mako] the hooks of %s do not run: the file is not trusted as it reads\r\n"+
		"[mako] review it and trust it with: %s\r\n", protocol.Printable(file), protocol.Printable(repotrust.AllowCommand(nodeID, file)))
}
