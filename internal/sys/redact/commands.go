package redact

import (
	"slices"
	"strings"

	"github.com/ironpark/ggrep/regexp"
)

// Some programs take a credential by a flag that means something else to
// others: -u is curl's user:password but docker's user ID, and -p with the
// password attached is mysql's alone. Those flags are read by program; one
// that says what it is, as --password does, is sensitive for any
// (isSensitiveCLIFlag).

// credentialFlags match, by program, an argument that gives a credential:
// attached to the flag as the last group, or, when that is empty, as the
// argument that follows.
var credentialFlags = func() map[string]*regexp.Regexp {
	var (
		// curl's flags without a value may stand before -u in one argument.
		curl     = regexp.MustCompile(`^(-[aBfgGiIjJklLMnNOpqRsSvZ0-9#]*[uU]|--(?:proxy-)?user(?:=|$))(.*)$`)
		mysql    = regexp.MustCompile(`^(-p)(.+)$`)
		redisCLI = regexp.MustCompile(`^(-a)(.*)$`)
	)
	flags := map[string]*regexp.Regexp{"curl": curl, "redis-cli": redisCLI, "sshpass": mysql}
	for _, program := range []string{"", "admin", "dump", "import", "check", "show"} {
		flags["mysql"+program] = mysql
		flags[strings.TrimSuffix("mariadb-"+program, "-")] = mysql
	}
	return flags
}()

var (
	// reCredentialProgram is a program of credentialFlags named in a line, by
	// its path or not, quoted or not, with arguments after it.
	reCredentialProgram = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.$-])(curl|redis-cli|sshpass|mysql(?:admin|dump|import|check|show)?|mariadb(?:-(?:admin|dump|import|check|show))?)(?:\.exe)?["'` + "`" + `]?[\s,]`)
	// credentialProgramNames are in what reCredentialProgram matches.
	credentialProgramNames = []string{"curl", "mysql", "mariadb", "sshpass", "redis-cli"}
	// reCommandWord is a word of a command line, or a string of a printed list.
	reCommandWord = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'[^']*'|[^\s"',](?:[^\s"']|"(?:[^"\\]|\\.)*"|'[^']*')*`)
)

// programOf is the program of credentialFlags that command names, "" for
// another.
func programOf(command string) string {
	name := strings.TrimSpace(command)
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.TrimSuffix(name, ".exe")
	if credentialFlags[name] == nil {
		return ""
	}
	return name
}

// redactCommandCredentials redacts the credentials that the commands in line
// give by the flags of credentialFlags.
func redactCommandCredentials(line string) string {
	if !slices.ContainsFunc(credentialProgramNames, func(name string) bool { return strings.Contains(line, name) }) {
		return line // most lines, and a search for the names is far cheaper
	}
	programs := reCredentialProgram.FindAllStringSubmatchIndex(line, -1)
	if programs == nil {
		return line
	}
	var out strings.Builder
	kept := 0
	for i, m := range programs {
		end := len(line)
		if i+1 < len(programs) {
			end = programs[i+1][2]
		}
		flag, start := credentialFlags[line[m[2]:m[3]]], m[1]
		follows := false
		for _, w := range reCommandWord.FindAllStringIndex(line[start:end], -1) {
			from, to := start+w[0], start+w[1]
			word := line[from:to]
			quoted := word[0] == '"' || word[0] == '\''
			if quoted {
				from, to = from+1, to-1
				word = line[from:to]
			}
			secret := -1 // where in word a credential starts
			if follows {
				secret, follows = 0, false
			} else if f := flag.FindStringSubmatchIndex(word); f != nil {
				if follows = f[4] == f[5]; !follows {
					secret = f[4]
				}
			}
			if secret >= 0 {
				out.WriteString(line[kept : from+secret])
				out.WriteString(Placeholder)
				kept = to
			}
			if !quoted && (strings.HasSuffix(word, ";") || strings.Trim(word, "|&") == "") {
				break // the next word is another command's
			}
		}
	}
	out.WriteString(line[kept:])
	return out.String()
}
