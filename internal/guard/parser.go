package guard

import (
	"path/filepath"
	"strings"
)

// shellWord represents a single parsed token in a shell command segment.
type shellWord struct {
	text          string   // unquoted / unescaped text (substitutions removed or kept as placeholder)
	raw           string   // original raw text of the word
	wasQuoted     bool     // true if any part of the word was single- or double-quoted
	fullyQuoted   bool     // true if the entire word was quoted
	hasVar        bool     // true if an unquoted or double-quoted $VAR expansion was seen
	varNames      []string // variable names referenced via $VAR or ${VAR}
	substitutions []string // raw inner commands from $(...) or `...` outside single quotes
}

// shellSegment represents one simple command within a pipeline.
type shellSegment struct {
	raw         string
	words       []shellWord
	pipelineID  int
	pipeIndex   int
	envAssigns  map[string]string // leading VAR=val assignments
	envSubCmds  map[string]string // leading VAR=$(...) substitution text
	cmdIndex    int               // index into words of effective command word (-1 if none)
	cmdRaw      string            // effective command word before filepath.Base
	cmdName     string            // filepath.Base of effective command word
	args        []shellWord       // words after effective command word
	isRemote    bool              // ssh/scp/sftp/rsync remote invocation
	nonExec     bool              // command -v / command -V lookup only
	viaNPX      bool              // invoked via npx/pnpx/bunx/npm exec/pnpm exec/yarn exec/bun x
	viaXargs    bool              // invoked via xargs
	isFuserKill bool              // fuser invoked with -k / --kill
	wrappedPA   bool              // already wrapped by `pa run` / `port-authority run`
	subCmds     []string          // all command substitutions found in this segment
	hasPipeIn   bool              // true if preceded by another segment in the same pipeline
}

// parsedCommand represents a shell command split into pipelines and segments.
type parsedCommand struct {
	pipelines  [][]shellSegment
	segments   []shellSegment
	isCompound bool // true when >1 non-empty pipeline exists across ;, &&, ||, \n, or &
}

// parseShellCommand tokenizes and classifies a shell command string.
func parseShellCommand(input string) parsedCommand {
	rawPipelines := splitAndTokenize(input)
	var out parsedCommand
	for pidx, rawSegs := range rawPipelines {
		var pipe []shellSegment
		for _, rs := range rawSegs {
			seg := classifySegment(rs, pidx, len(pipe))
			seg.hasPipeIn = len(pipe) > 0
			pipe = append(pipe, seg)
			out.segments = append(out.segments, seg)
		}
		if len(pipe) > 0 {
			out.pipelines = append(out.pipelines, pipe)
		}
	}
	out.isCompound = len(out.pipelines) > 1
	return out
}

type rawSegment struct {
	raw   string
	words []shellWord
}

// splitAndTokenize splits input into pipelines (separated by ;, &&, ||, &, \n)
// and segments within each pipeline (separated by |), while properly handling
// quotes, backslash escapes, unquoted # comments, redirections, $(...), and backticks.
func splitAndTokenize(input string) [][]rawSegment {
	var pipelines [][]rawSegment
	var curPipe []rawSegment
	var curWords []shellWord

	n := len(input)
	i := 0
	segStart := 0

	var wordBuf strings.Builder
	var rawBuf strings.Builder
	var curSubs []string
	var curVars []string
	inWord := false
	wasQuoted := false
	hadUnquoted := false
	hasVar := false

	flushWord := func() {
		if !inWord {
			return
		}
		curWords = append(curWords, shellWord{
			text:          wordBuf.String(),
			raw:           rawBuf.String(),
			wasQuoted:     wasQuoted,
			fullyQuoted:   wasQuoted && !hadUnquoted,
			hasVar:        hasVar,
			varNames:      curVars,
			substitutions: curSubs,
		})
		wordBuf.Reset()
		rawBuf.Reset()
		curSubs = nil
		curVars = nil
		inWord = false
		wasQuoted = false
		hadUnquoted = false
		hasVar = false
	}

	flushSegment := func(end int) {
		flushWord()
		raw := strings.TrimSpace(input[segStart:end])
		if len(curWords) > 0 {
			curPipe = append(curPipe, rawSegment{raw: raw, words: curWords})
		}
		curWords = nil
	}

	flushPipeline := func(end int) {
		flushSegment(end)
		if len(curPipe) > 0 {
			pipelines = append(pipelines, curPipe)
		}
		curPipe = nil
	}

	skipNextWord := false // used for redirection targets like `> /dev/null`
	maybeFlushRedir := func() {
		if skipNextWord && inWord {
			// Discard redirection target token so it does not pollute command/args.
			wordBuf.Reset()
			rawBuf.Reset()
			curSubs = nil
			curVars = nil
			inWord = false
			wasQuoted = false
			hadUnquoted = false
			hasVar = false
			skipNextWord = false
			return
		}
		flushWord()
	}

	for i < n {
		ch := input[i]

		// Unquoted whitespace separates words.
		if ch == ' ' || ch == '\t' || ch == '\r' {
			maybeFlushRedir()
			i++
			continue
		}

		// Unquoted # at word start begins a comment until newline.
		if ch == '#' && !inWord {
			for i < n && input[i] != '\n' {
				i++
			}
			continue
		}

		// Unquoted newline or semicolon ends the pipeline.
		if ch == '\n' || ch == ';' {
			if skipNextWord && inWord {
				maybeFlushRedir()
			}
			skipNextWord = false
			flushPipeline(i)
			i++
			segStart = i
			continue
		}

		// Unquoted || or |
		if ch == '|' {
			if skipNextWord && inWord {
				maybeFlushRedir()
			}
			skipNextWord = false
			if i+1 < n && input[i+1] == '|' {
				flushPipeline(i)
				i += 2
				segStart = i
			} else {
				flushSegment(i)
				i++
				segStart = i
			}
			continue
		}

		// Unquoted &&, &>, or background &
		if ch == '&' {
			if i+1 < n && input[i+1] == '&' {
				if skipNextWord && inWord {
					maybeFlushRedir()
				}
				skipNextWord = false
				flushPipeline(i)
				i += 2
				segStart = i
				continue
			}
			if i+1 < n && input[i+1] == '>' {
				maybeFlushRedir()
				i += 2
				if i < n && input[i] == '>' {
					i++
				}
				skipNextWord = true
				continue
			}
			if skipNextWord && inWord {
				maybeFlushRedir()
			}
			skipNextWord = false
			flushPipeline(i)
			i++
			segStart = i
			continue
		}

		// Basic unquoted redirections: 2>&1, >/dev/null, >>log, <in, <<<str
		if ch == '>' || ch == '<' {
			// If the accumulated word is purely digits (fd number like `2`), discard it.
			if inWord && !wasQuoted && isAllDigits(wordBuf.String()) {
				wordBuf.Reset()
				rawBuf.Reset()
				inWord = false
				hadUnquoted = false
			} else {
				maybeFlushRedir()
			}
			i++
			if i < n && input[i] == ch {
				i++
				if ch == '<' && i < n && input[i] == '<' {
					i++
				}
			}
			if i < n && input[i] == '&' {
				i++
				// Consume target fd/word attached to >& like `2>&1` or `>&-`.
				for i < n && input[i] != ' ' && input[i] != '\t' && input[i] != '\n' &&
					input[i] != ';' && input[i] != '|' && input[i] != '&' {
					i++
				}
				continue
			}
			// Check if target is immediately attached (`>/dev/null`) or next word (`> /dev/null`).
			if i < n && input[i] != ' ' && input[i] != '\t' && input[i] != '\n' &&
				input[i] != ';' && input[i] != '|' && input[i] != '&' {
				// Skip inline target word, respecting quotes.
				skipInlineWord(input, &i)
				continue
			}
			skipNextWord = true
			continue
		}

		// Single quote literal.
		if ch == '\'' {
			inWord = true
			wasQuoted = true
			rawBuf.WriteByte(ch)
			i++
			for i < n && input[i] != '\'' {
				wordBuf.WriteByte(input[i])
				rawBuf.WriteByte(input[i])
				i++
			}
			if i < n && input[i] == '\'' {
				rawBuf.WriteByte(input[i])
				i++
			}
			continue
		}

		// Double quote string: respects \ escapes and extracts $(...) and `...`.
		if ch == '"' {
			inWord = true
			wasQuoted = true
			rawBuf.WriteByte(ch)
			i++
			for i < n && input[i] != '"' {
				c := input[i]
				if c == '\\' && i+1 < n {
					next := input[i+1]
					rawBuf.WriteByte(c)
					rawBuf.WriteByte(next)
					if next == '\n' {
						i += 2
						continue
					}
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						wordBuf.WriteByte(next)
						i += 2
						continue
					}
					wordBuf.WriteByte(c)
					wordBuf.WriteByte(next)
					i += 2
					continue
				}
				if c == '$' && i+1 < n && input[i+1] == '(' {
					inner, nextIdx := readParenSub(input, i)
					curSubs = append(curSubs, inner)
					rawBuf.WriteString(input[i:nextIdx])
					wordBuf.WriteString(input[i:nextIdx])
					i = nextIdx
					continue
				}
				if c == '`' {
					inner, nextIdx := readBacktickSub(input, i)
					curSubs = append(curSubs, inner)
					rawBuf.WriteString(input[i:nextIdx])
					wordBuf.WriteString(input[i:nextIdx])
					i = nextIdx
					continue
				}
				if c == '$' {
					if vname, endIdx := readVarRef(input, i); vname != "" {
						hasVar = true
						curVars = append(curVars, vname)
						rawBuf.WriteString(input[i:endIdx])
						wordBuf.WriteString(input[i:endIdx])
						i = endIdx
						continue
					}
				}
				wordBuf.WriteByte(c)
				rawBuf.WriteByte(c)
				i++
			}
			if i < n && input[i] == '"' {
				rawBuf.WriteByte(input[i])
				i++
			}
			continue
		}

		// Unquoted backslash escape.
		if ch == '\\' && i+1 < n {
			next := input[i+1]
			if next == '\n' {
				i += 2
				continue
			}
			inWord = true
			hadUnquoted = true
			rawBuf.WriteByte(ch)
			rawBuf.WriteByte(next)
			wordBuf.WriteByte(next)
			i += 2
			continue
		}

		// Unquoted $(...) command substitution.
		if ch == '$' && i+1 < n && input[i+1] == '(' {
			inWord = true
			hadUnquoted = true
			inner, nextIdx := readParenSub(input, i)
			curSubs = append(curSubs, inner)
			rawBuf.WriteString(input[i:nextIdx])
			wordBuf.WriteString(input[i:nextIdx])
			i = nextIdx
			continue
		}

		// Unquoted backtick command substitution.
		if ch == '`' {
			inWord = true
			hadUnquoted = true
			inner, nextIdx := readBacktickSub(input, i)
			curSubs = append(curSubs, inner)
			rawBuf.WriteString(input[i:nextIdx])
			wordBuf.WriteString(input[i:nextIdx])
			i = nextIdx
			continue
		}

		// Unquoted variable reference $VAR / ${VAR}.
		if ch == '$' {
			if vname, endIdx := readVarRef(input, i); vname != "" {
				inWord = true
				hadUnquoted = true
				hasVar = true
				curVars = append(curVars, vname)
				rawBuf.WriteString(input[i:endIdx])
				wordBuf.WriteString(input[i:endIdx])
				i = endIdx
				continue
			}
		}

		// Regular character.
		inWord = true
		hadUnquoted = true
		wordBuf.WriteByte(ch)
		rawBuf.WriteByte(ch)
		i++
	}

	if skipNextWord && inWord {
		maybeFlushRedir()
	}
	flushPipeline(n)
	return pipelines
}

func skipInlineWord(input string, idx *int) {
	n := len(input)
	i := *idx
	for i < n {
		ch := input[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == ';' || ch == '|' || ch == '&' {
			break
		}
		if ch == '\'' {
			i++
			for i < n && input[i] != '\'' {
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if ch == '"' {
			i++
			for i < n && input[i] != '"' {
				if input[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if ch == '\\' && i+1 < n {
			i += 2
			continue
		}
		i++
	}
	*idx = i
}

// readParenSub reads a $(...) substitution starting at input[start] == '$', input[start+1] == '('.
// Handles nested parens, quotes, backslash escapes, and backticks.
func readParenSub(input string, start int) (inner string, nextIdx int) {
	n := len(input)
	i := start + 2
	// Arithmetic expansion $((...)) is not a command substitution.
	if i < n && input[i] == '(' {
		depth := 2
		i++
		for i < n && depth > 0 {
			if input[i] == '(' {
				depth++
			} else if input[i] == ')' {
				depth--
			}
			i++
		}
		return "", i
	}
	depth := 1
	bodyStart := i
	for i < n && depth > 0 {
		ch := input[i]
		if ch == '\\' && i+1 < n {
			i += 2
			continue
		}
		if ch == '\'' {
			i++
			for i < n && input[i] != '\'' {
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if ch == '"' {
			i++
			for i < n && input[i] != '"' {
				if input[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if input[i] == '$' && i+1 < n && input[i+1] == '(' {
					_, i = readParenSub(input, i)
					continue
				}
				if input[i] == '`' {
					_, i = readBacktickSub(input, i)
					continue
				}
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if ch == '`' {
			_, i = readBacktickSub(input, i)
			continue
		}
		if ch == '(' {
			depth++
			i++
			continue
		}
		if ch == ')' {
			depth--
			if depth == 0 {
				return input[bodyStart:i], i + 1
			}
			i++
			continue
		}
		i++
	}
	return input[bodyStart:i], i
}

// readBacktickSub reads a `...` command substitution starting at input[start] == '`'.
func readBacktickSub(input string, start int) (inner string, nextIdx int) {
	n := len(input)
	i := start + 1
	var buf strings.Builder
	for i < n {
		ch := input[i]
		if ch == '\\' && i+1 < n {
			next := input[i+1]
			if next == '`' || next == '\\' || next == '$' {
				buf.WriteByte(next)
				i += 2
				continue
			}
		}
		if ch == '`' {
			return buf.String(), i + 1
		}
		buf.WriteByte(ch)
		i++
	}
	return buf.String(), i
}

// readVarRef extracts a shell variable name from $NAME or ${NAME}.
func readVarRef(input string, start int) (name string, endIdx int) {
	n := len(input)
	if start+1 >= n {
		return "", start + 1
	}
	i := start + 1
	if input[i] == '{' {
		i++
		ns := i
		if i < n && isIdentStart(input[i]) {
			i++
			for i < n && isIdentChar(input[i]) {
				i++
			}
			name = input[ns:i]
		}
		for i < n && input[i] != '}' {
			i++
		}
		if i < n {
			i++
		}
		return name, i
	}
	if isIdentStart(input[i]) {
		ns := i
		i++
		for i < n && isIdentChar(input[i]) {
			i++
		}
		return input[ns:i], i
	}
	return "", start + 1
}

// classifySegment finds leading env assignments, strips wrapper prefixes, and identifies the effective command word.
func classifySegment(rs rawSegment, pipelineID, pipeIndex int) shellSegment {
	seg := shellSegment{
		raw:        rs.raw,
		words:      rs.words,
		pipelineID: pipelineID,
		pipeIndex:  pipeIndex,
		cmdIndex:   -1,
		envAssigns: map[string]string{},
		envSubCmds: map[string]string{},
	}
	for _, w := range rs.words {
		if len(w.substitutions) > 0 {
			seg.subCmds = append(seg.subCmds, w.substitutions...)
		}
	}

	idx := 0
	n := len(rs.words)

	// Consume leading VAR=val assignments.
	for idx < n {
		if k, v, ok := splitEnvAssign(rs.words[idx]); ok {
			seg.envAssigns[k] = v
			if len(rs.words[idx].substitutions) > 0 {
				seg.envSubCmds[k] = rs.words[idx].substitutions[0]
			}
			idx++
			continue
		}
		break
	}

	// Unwrap prefix commands (sudo, nohup, command, env, exec, time, npx, pnpx, bunx, xargs, etc.).
	for idx < n {
		w := rs.words[idx]
		if w.wasQuoted {
			break
		}
		base := normalizeCmdName(w.text)
		switch base {
		case "sudo":
			idx = skipSudo(rs.words, idx+1)
			continue
		case "nohup", "builtin":
			idx++
			continue
		case "time":
			idx++
			for idx < n && rs.words[idx].text == "-p" {
				idx++
			}
			continue
		case "exec":
			idx = skipExec(rs.words, idx+1)
			continue
		case "command":
			nextIdx, nonExec := skipCommandBuiltin(rs.words, idx+1)
			if nonExec {
				seg.nonExec = true
			}
			idx = nextIdx
			continue
		case "env":
			idx = skipEnv(rs.words, idx+1, seg.envAssigns, seg.envSubCmds)
			continue
		case "npx", "pnpx", "bunx":
			seg.viaNPX = true
			idx = skipNPX(rs.words, idx+1)
			continue
		case "xargs":
			seg.viaXargs = true
			idx = skipXargs(rs.words, idx+1)
			continue
		}
		break
	}

	if idx >= n {
		return seg
	}

	// Handle `npm exec <cmd>`, `pnpm exec <cmd>`, `yarn exec <cmd>`, `bun x <cmd>`.
	base := normalizeCmdName(rs.words[idx].text)
	if (base == "npm" || base == "pnpm" || base == "yarn") && idx+1 < n && rs.words[idx+1].text == "exec" {
		next := skipNPX(rs.words, idx+2)
		if next < n {
			seg.viaNPX = true
			idx = next
			base = normalizeCmdName(rs.words[idx].text)
		}
	} else if base == "bun" && idx+1 < n && rs.words[idx+1].text == "x" {
		next := skipNPX(rs.words, idx+2)
		if next < n {
			seg.viaNPX = true
			idx = next
			base = normalizeCmdName(rs.words[idx].text)
		}
	}

	seg.cmdIndex = idx
	seg.cmdRaw = rs.words[idx].text
	seg.cmdName = base
	seg.args = rs.words[idx+1:]

	// Strip npm version suffix from npx invocations like `kill-port@2.0.1` -> `kill-port`.
	if seg.viaNPX {
		seg.cmdName = stripPackageVersion(seg.cmdName)
	}

	switch seg.cmdName {
	case "ssh", "scp", "sftp", "rsync", "mosh":
		seg.isRemote = true
	case "fuser":
		seg.isFuserKill = hasFuserKillFlag(seg.args)
	case "pa", "port-authority":
		if len(seg.args) > 0 && seg.args[0].text == "run" {
			seg.wrappedPA = true
		}
	}

	return seg
}

func normalizeCmdName(raw string) string {
	return strings.ToLower(filepath.Base(raw))
}

func stripPackageVersion(name string) string {
	if strings.HasPrefix(name, "@") {
		if slash := strings.IndexByte(name, '/'); slash > 0 {
			rest := name[slash+1:]
			if at := strings.IndexByte(rest, '@'); at > 0 {
				return name[:slash+1+at]
			}
		}
		return name
	}
	if at := strings.IndexByte(name, '@'); at > 0 {
		return name[:at]
	}
	return name
}

func splitEnvAssign(w shellWord) (key, val string, ok bool) {
	// Key must be unquoted and match [A-Za-z_][A-Za-z0-9_]*.
	eq := strings.IndexByte(w.raw, '=')
	if eq <= 0 {
		return "", "", false
	}
	lhs := w.raw[:eq]
	if !isIdentStart(lhs[0]) {
		return "", "", false
	}
	for i := 1; i < len(lhs); i++ {
		if !isIdentChar(lhs[i]) {
			return "", "", false
		}
	}
	tEq := strings.IndexByte(w.text, '=')
	if tEq <= 0 {
		return lhs, "", true
	}
	return lhs, w.text[tEq+1:], true
}

func skipSudo(words []shellWord, idx int) int {
	for idx < len(words) {
		t := words[idx].text
		if t == "--" {
			return idx + 1
		}
		if !strings.HasPrefix(t, "-") || t == "-" {
			break
		}
		// Value-taking sudo options.
		switch t {
		case "-u", "-g", "-p", "-C", "-h", "-D", "-R", "-T", "-U", "-r", "-t":
			idx += 2
			continue
		}
		idx++
	}
	return idx
}

func skipExec(words []shellWord, idx int) int {
	for idx < len(words) {
		t := words[idx].text
		if t == "--" {
			return idx + 1
		}
		if t == "-a" {
			idx += 2
			continue
		}
		if strings.HasPrefix(t, "-") && len(t) > 1 {
			idx++
			continue
		}
		break
	}
	return idx
}

func skipCommandBuiltin(words []shellWord, idx int) (int, bool) {
	nonExec := false
	for idx < len(words) {
		t := words[idx].text
		if t == "--" {
			return idx + 1, nonExec
		}
		if !strings.HasPrefix(t, "-") || t == "-" {
			break
		}
		if strings.ContainsAny(t[1:], "vV") {
			nonExec = true
		}
		idx++
	}
	return idx, nonExec
}

func skipEnv(words []shellWord, idx int, envAssigns map[string]string, envSubCmds map[string]string) int {
	for idx < len(words) {
		t := words[idx].text
		if t == "--" {
			idx++
			break
		}
		if t == "-u" || t == "-C" || t == "-S" || t == "--unset" || t == "--chdir" || t == "--split-string" {
			idx += 2
			continue
		}
		if strings.HasPrefix(t, "-") && len(t) > 1 {
			idx++
			continue
		}
		if k, v, ok := splitEnvAssign(words[idx]); ok {
			envAssigns[k] = v
			if len(words[idx].substitutions) > 0 {
				envSubCmds[k] = words[idx].substitutions[0]
			}
			idx++
			continue
		}
		break
	}
	return idx
}

func skipNPX(words []shellWord, idx int) int {
	for idx < len(words) {
		t := words[idx].text
		if t == "--" {
			return idx + 1
		}
		if !strings.HasPrefix(t, "-") || t == "-" {
			break
		}
		switch t {
		case "-p", "--package", "-c", "--call", "--cache", "--shell", "--userconfig":
			idx += 2
			continue
		}
		idx++
	}
	return idx
}

func skipXargs(words []shellWord, idx int) int {
	for idx < len(words) {
		t := words[idx].text
		if t == "--" {
			return idx + 1
		}
		if !strings.HasPrefix(t, "-") || t == "-" {
			break
		}
		if strings.HasPrefix(t, "--") {
			switch t {
			case "--max-args", "--max-lines", "--replace", "--delimiter",
				"--max-procs", "--max-chars", "--arg-file":
				idx += 2
				continue
			}
			idx++
			continue
		}
		// Short flags (may be bundled, e.g. -rn1, -0I{}).
		flags := t[1:]
		consumedValue := false
		for j := 0; j < len(flags); j++ {
			f := flags[j]
			if f == 'n' || f == 'L' || f == 'I' || f == 'd' || f == 'E' ||
				f == 'P' || f == 's' || f == 'a' || f == 'J' || f == 'R' || f == 'S' {
				if j+1 >= len(flags) {
					// Value is in the next word.
					idx++
				}
				consumedValue = true
				break
			}
		}
		_ = consumedValue
		idx++
	}
	return idx
}

func hasFuserKillFlag(args []shellWord) bool {
	for _, a := range args {
		t := a.text
		if t == "--" {
			break
		}
		if t == "--kill" {
			return true
		}
		if strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && len(t) > 1 {
			if strings.ContainsRune(t[1:], 'k') {
				return true
			}
		}
	}
	return false
}

func isIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
