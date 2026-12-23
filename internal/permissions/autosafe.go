package permissions

import (
	"os"
	"path"
	"regexp"
	"strings"
)

var (
	forkBomb     = regexp.MustCompile(`([a-zA-Z0-9_:]+)\s*\(\s*\)\s*\{\s*([a-zA-Z0-9_:]+)\s*\|\s*([a-zA-Z0-9_:]+)\s*&`)
	driveRoot    = regexp.MustCompile(`^[a-z]:/*(?:\*)?$`)
	rawDevice    = regexp.MustCompile(`^/dev/(?:[svh]d[a-z]|xvd[a-z]|nvme\d|r?disk\d|mmcblk\d|mapper/|md\d)`)
	protectedRef = regexp.MustCompile(`^(?:refs/heads/)?(?:main|master|release(?:/.*)?)$`)
	secretPath   = regexp.MustCompile(`(?:^|[/@=<:\s])(?:\.ssh|\.aws)(?:/|$)|(?:^|[/@=<:\s])id_rsa(?:$|[^.\w])|/etc/shadow\b`)
)

// EvaluateDanger checks literal commands, not arbitrary code or runtime
// expansions. Never include command arguments (possibly secrets) in reasons.
func EvaluateDanger(command string) (bool, string, string) {
	category, reason := danger(strings.ToLower(command), 0)
	return category != "", category, reason
}

func danger(command string, depth int) (string, string) {
	if depth > 16 {
		return "nesting", "shell nesting exceeds inspection limit"
	}

	var words []string
	var word strings.Builder
	var quote byte
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	secret, send := false, false
	for i := 0; i <= len(command); i++ {
		c := byte(';')
		if i < len(command) {
			c = command[i]
			if quote == 0 && c == '(' && word.Len() > 0 && i+1 < len(command) && command[i+1] == ')' {
				if m := forkBomb.FindStringSubmatch(command[i-word.Len():]); m != nil && m[1] == m[2] && m[2] == m[3] {
					return "fork-bomb", "recursive process fork"
				}
			}
			if c == '\\' && quote != '\'' && i+1 < len(command) {
				next := command[i+1]
				if next == '\n' {
					i++
					continue
				}
				if !(word.Len() >= 2 && word.String()[1] == ':') && (quote == 0 || strings.ContainsRune("\"$`\\", rune(next))) {
					word.WriteByte(next)
					i++
					continue
				}
			}
			if c == quote && quote != 0 {
				quote = 0
				continue
			}
			if quote == 0 && (c == '\'' || c == '"') {
				quote = c
				continue
			}
			if quote != '\'' && (c == '`' || c == '$' && i+1 < len(command) && command[i+1] == '(') {
				end := byte('`')
				if c == '$' {
					end = ')'
					i++
				}
				start := i + 1
				for i = start; i < len(command) && command[i] != end; i++ {
				}
				if cat, msg := danger(command[start:i], depth+1); cat != "" {
					return cat, msg
				}
				word.WriteString(command[start:i])
				continue
			}
			if quote != 0 {
				word.WriteByte(c)
				continue
			}
			if c == '#' && word.Len() == 0 {
				for i < len(command) && command[i] != '\n' {
					i++
				}
				c = '\n'
			}
		}
		if !strings.ContainsRune(" \t\r\n;|&()<>`", rune(c)) {
			word.WriteByte(c)
			continue
		}
		flush()
		if c == ' ' || c == '\t' || c == '<' || c == '>' {
			continue
		}
		if len(words) > 0 {
			args := unwrap(words)
			if len(args) > 0 {
				name := strings.TrimSuffix(path.Base(strings.ReplaceAll(args[0], `\`, "/")), ".exe")
				if cat, msg := dangerCommand(name, args[1:], depth); cat != "" {
					return cat, msg
				}
				send = send || name == "curl" || name == "wget" || name == "nc" || name == "ncat" || name == "netcat"
				secret = secret || secretPath.MatchString(strings.Join(args[1:], " "))
				if secret && send {
					return "credentials", "possible credential transfer over network"
				}
			}
			words = words[:0]
		}
		if c != '|' || i+1 < len(command) && command[i+1] == '|' {
			secret, send = false, false
		}
	}
	return "", ""
}

func unwrap(words []string) []string {
	for len(words) > 0 {
		rest := words
		name := path.Base(words[0])
		assignment := strings.Contains(words[0], "=")
		words = words[1:]
		switch name {
		case "sudo", "env", "command", "exec", "nohup", "time", "xargs", "builtin", "do", "then", "else", "if", "while", "!", "{":
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				option := words[0]
				words = words[1:]
				if len(words) > 0 && (option == "-u" || option == "-g" || option == "-n" && name == "xargs") {
					words = words[1:]
				}
			}
		default:
			if !assignment {
				return rest
			}
		}
	}
	return nil
}

func dangerousRoot(arg string) bool {
	arg = strings.TrimPrefix(arg, "-path:")
	arg = strings.ReplaceAll(arg, `\`, "/")
	if driveRoot.MatchString(arg) {
		return true
	}
	arg = path.Clean(arg)
	arg = strings.TrimSuffix(arg, "/*")
	switch arg {
	case "", "/", "~", "$home", "${home}", "$env:userprofile", "%userprofile%", "/etc", "/usr", "/var", "/home", "/root", "/boot", "/bin", "/sbin", "/lib", "/sys", "/windows", "/opt", "/dev", "/proc":
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && arg == strings.ToLower(strings.ReplaceAll(home, `\`, "/")) {
		return true
	}
	return false
}

func dangerCommand(name string, args []string, depth int) (string, string) {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "pwsh", "powershell", "cmd", "eval":
		for i, a := range args {
			if name == "eval" {
				return danger(strings.Join(args, " "), depth+1)
			}
			if a == "/c" || a == "-command" || strings.HasPrefix(a, "-") && strings.HasSuffix(a, "c") {
				return danger(strings.Join(args[i+1:], " "), depth+1)
			}
		}
	case "rm", "rd", "rmdir", "remove-item", "del", "erase", "ri":
		for _, a := range args {
			if dangerousRoot(a) {
				return "delete-root", "removal of system, drive or home directory"
			}
		}
	case "shutdown", "poweroff", "reboot", "halt":
		return "power", "system power operation"
	case "systemctl":
		for _, a := range args {
			if a == "poweroff" || a == "reboot" || a == "halt" {
				return "power", "system power operation"
			}
		}
	case "dd":
		for _, a := range args {
			if dst, ok := strings.CutPrefix(a, "of="); ok && rawDevice.MatchString(path.Clean(dst)) {
				return "disk", "raw block device overwrite"
			}
		}
	case "format":
		for _, a := range args {
			if driveRoot.MatchString(strings.ReplaceAll(a, `\`, "/")) {
				return "disk", "drive format"
			}
		}
	case "wipefs", "fdisk", "parted", "sfdisk", "diskpart":
		return "disk", "partition or filesystem modification"
	case "git":
		force, push, target := false, false, false
		for _, a := range args {
			if !push {
				push = a == "push"
				continue
			}
			if a == "--force" || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "f") {
				force = true
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			ref := strings.TrimPrefix(a, "+")
			if _, dst, ok := strings.Cut(ref, ":"); ok {
				ref = dst
			}
			if protectedRef.MatchString(ref) {
				target = true
				if strings.HasPrefix(a, "+") {
					return "git-force", "forced update of protected branch"
				}
			}
		}
		if force && target {
			return "git-force", "forced update of protected branch"
		}
	default:
		if strings.HasPrefix(name, "mkfs") {
			return "disk", "filesystem format"
		}
	}
	return "", ""
}
