package daemon

import (
	"os"
	"testing"
)

// TestMain gives the tests a mako folder of their own: a daemon reads its
// extensions, and compiles them into, the folder MAKO_HOME names, which
// would otherwise be the user's. And a home folder of their own: a daemon
// lets in the keys of the user's ~/.ssh/authorized_keys, and is vouched
// for by the user's SSH key, which would let the tests' daemons in to each
// other and list keys the tests did not.
func TestMain(m *testing.M) {
	if mode := os.Getenv("MAKO_TEST_ACP_SERVER"); mode != "" {
		runFakeACPTestServer(mode)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == agentSecretAskpassArg {
		// The test binary as the askpass mako-secret exec --askpass gives
		// its command, which is this program.
		os.Exit(runAgentSecretAskpass(os.Args[2:], os.Stdout, os.Stderr))
	}
	if value := os.Getenv("MAKO_TEST_SECRET_EXEC"); value != "" {
		// The test binary as mako-secret exec, with value for every secret.
		get := func(string) ([]byte, error) { return []byte(value), nil }
		os.Exit(runSecretExec(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, get))
	}
	if socket := os.Getenv("MAKO_TEST_MCP_EXEC_SOCKET"); socket != "" {
		// The test binary as the agent-mcp-exec launcher an agent starts.
		if err := runAgentMCPExec([]string{socket, os.Getenv("MAKO_TEST_MCP_EXEC_SERVER")}, os.Stderr); err != nil {
			os.Stderr.WriteString("agent-mcp-exec: " + err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	home, err := os.MkdirTemp("", "mako-daemon-test-")
	if err != nil {
		panic(err)
	}
	user, err := os.MkdirTemp("", "mako-daemon-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MAKO_HOME", home)
	os.Setenv("HOME", user)
	os.Unsetenv("SSH_AUTH_SOCK")
	code := m.Run()
	os.RemoveAll(home)
	os.RemoveAll(user)
	os.Exit(code)
}
