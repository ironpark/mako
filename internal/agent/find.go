package agent

import "github.com/ironpark/mako/internal/sys/safeexec"

// Find is where program is: on the PATH, else in the folders installers put
// programs in on this OS, else in dirs, folders under the home folder the
// agent's own installer uses. The PATH a desktop gives an app, or a
// service, may leave out where the user's shell finds the agent.
func Find(program string, dirs ...string) (string, error) {
	return safeexec.FindBinary(program, dirs...)
}

// ProgramName is a program's name without its folder and, on Windows, the
// extension that runs it: claude for C:\…\npm\claude.cmd.
func ProgramName(program string) string {
	return safeexec.ProgramName(program)
}
