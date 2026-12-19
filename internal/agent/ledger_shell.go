package agent

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Budget hints, not a shell sandbox. Keep quoted literals together so a
// pattern, replacement or diagnostic redirect doesn't look like another tool.
var (
	shellToken   = regexp.MustCompile(`[0-9]*>&[0-9]+|&>>?|(?:[^\s'";|&()<>\\]|\\.|'[^']*'|"(?:[^"\\]|\\.)*")+|>>?|<<-?|[;|&()\n]`)
	shellRead    = regexp.MustCompile(`^(cat|head|tail|less|more|nl|bat|rg|grep|egrep|fgrep|find|ls|tree|wc|awk|cut|sort|stat|du|fd|ag|strings|Get-Content|Select-String|type|jq|xxd|od|file|diff|readlink|realpath)$`)
	inplace      = regexp.MustCompile(`^(-[a-zA-Z]*i.*|--in-place(?:=.*)?)$`)
	verification = regexp.MustCompile(`^(?:(?:go|cargo|npm|pnpm|yarn|bun|deno|make|mvn|gradle|dotnet|uv)(?: (?:-\S+|run|exec|workspace \S+))* (?:test(?::\S+)?|build|check|vet|lint|verify)|(?:python3? -m |uv run |npx )?(?:pytest|unittest|jest|vitest|tsc|golangci-lint|eslint|ruff)|git diff --check)(?: |$)`)
)

func classifyShell(command string, depth int) activity {
	a := activity{exec: true}
	if depth > 4 {
		a.read = true
		return a
	}
	var fields []string
	var piped, redirected bool
	var redirect string
	tokens := shellToken.FindAllString(command, -1)
	for _, token := range append(tokens, ";") {
		switch token {
		case ";", "|", "&", "(", ")", "\n":
			if len(fields) != 0 {
				part := shellPart(fields, depth, piped, redirected)
				a.read = a.read || part.read
				a.write = a.write || part.write
				a.cleanup = a.cleanup || part.cleanup
				a.check = a.check || part.check
				if part.read && !part.write {
					a.readFiles = addPaths(a.readFiles, part.paths)
				} else {
					a.readFiles = addPaths(a.readFiles, part.readFiles)
					a.paths = addPaths(a.paths, part.paths)
				}
			}
			fields = nil
			piped, redirected, redirect = token == "|", false, ""
		case ">", ">>", "<", "<<", "<<-":
			redirect = token
		case "&>", "&>>":
			redirect = ">"
		default:
			word := strings.Trim(token, `"'`)
			switch redirect {
			case ">", ">>":
				redirected = true
				if word != "/dev/null" && !strings.HasPrefix(word, "/dev/fd/") {
					a.write = true
					a.paths = addPaths(a.paths, []string{filepath.Clean(word)})
				}
			case "<":
				if word != "/dev/null" {
					a.read = true
					a.readFiles = addPaths(a.readFiles, []string{filepath.Clean(word)})
				}
			case "":
				if !strings.HasPrefix(strings.TrimLeft(token, "0123456789"), ">&") {
					fields = append(fields, word)
				}
			}
			redirect = ""
		}
	}
	if !a.write {
		a.paths = a.readFiles
	}
	return a
}

func shellPart(fields []string, depth int, piped, redirected bool) activity {
	for len(fields) > 0 && (strings.Contains(fields[0], "=") || fields[0] == "env" || fields[0] == "command" || fields[0] == "sudo") {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return activity{}
	}
	cmd, args := filepath.Base(fields[0]), fields[1:]
	if (cmd == "bash" || cmd == "sh" || cmd == "zsh") && len(args) >= 2 && strings.HasSuffix(args[0], "c") {
		return classifyShell(args[1], depth+1)
	}
	if cmd == "git" {
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			if (args[0] == "-C" || args[0] == "-c") && len(args) > 1 {
				args = args[1:]
			}
			args = args[1:]
		}
	}
	line := cmd + " " + strings.Join(args, " ")
	if verification.MatchString(line) {
		return activity{check: true}
	}
	a := activity{read: shellRead.MatchString(cmd)}
	switch cmd {
	case "git":
		if len(args) > 0 {
			switch args[0] {
			case "grep", "show", "diff", "status", "log", "ls-files", "blame", "ls-tree":
				a.read = true
			}
		}
	case "sed", "perl":
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") || arg == "--" {
				break
			}
			if inplace.MatchString(arg) {
				a.write = true
				break
			}
		}
		a.read = !a.write
	case "rm", "rmdir", "unlink":
		a.cleanup, a.write = true, true
	case "touch", "tee", "cp", "mv", "mkdir", "patch":
		a.write = true
	case "gofmt":
		for _, arg := range args {
			if arg == "-w" {
				a.write = true
			}
		}
		a.read = !a.write
	case "cat":
		if len(args) == 0 && (piped || redirected) {
			a.read = false
		}
	case "head", "tail":
		if piped && (len(args) == 0 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) || (len(args) == 2 && (args[0] == "-n" || args[0] == "-c"))) {
			a.read = false
		}
	}
	if len(args) > 0 && (a.write || a.read) {
		last := args[len(args)-1]
		if last != "" && !strings.HasPrefix(last, "-") {
			a.paths = []string{filepath.Clean(last)}
		}
	}
	return a
}
