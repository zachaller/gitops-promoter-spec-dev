package git

// Pure-Go emulation of `git interpret-trailers` (default configuration: separator ':', comment character '#',
// where=end, ifExists=addIfDifferentNeighbor, ifMissing=add), as GIT-35 and GIT-37 require.

import (
	"encoding/json"
	"strings"
)

var gitGeneratedPrefixes = []string{"Signed-off-by: ", "(cherry picked from commit "}

const commentChar = "#"

func isSpace(c byte) bool {
	// git's isspace (sane_ctype): space, \t, \n, \r (not \v, \f).
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// nextLine returns the index just after the newline that ends the line starting at i (or len(s)).
func nextLine(s string, i int) int {
	if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
		return i + j + 1
	}
	return len(s)
}

// lastLine is git's last_line(buf, len): start of the last line of buf[:n] (a trailing newline belongs to it).
func lastLine(buf string, n int) int {
	if n == 0 {
		return -1
	}
	if n == 1 {
		return 0
	}
	for i := n - 2; i >= 0; i-- {
		if buf[i] == '\n' {
			return i + 1
		}
	}
	return 0
}

// isBlankLine: the line starting at s consists of whitespace up to its newline (or end).
func isBlankLine(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			return true
		}
		if !isSpace(s[i]) {
			return false
		}
	}
	return true
}

// findSeparator is git's find_separator with separators ":".
func findSeparator(line string) int {
	whitespaceFound := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == ':' {
			return i
		}
		if !whitespaceFound && (isAlnum(c) || c == '-') {
			continue
		}
		if i != 0 && (c == ' ' || c == '\t') {
			whitespaceFound = true
			continue
		}
		break
	}
	return -1
}

func findPatchStart(s string) int {
	for i := 0; i < len(s); i = nextLine(s, i) {
		if strings.HasPrefix(s[i:], "---") && len(s) > i+3 && isSpace(s[i+3]) {
			return i
		}
	}
	return len(s)
}

const cutLine = "------------------------ >8 ------------------------\n"

// locateEnd is wt_status_locate_end: the position of the scissors line, or n.
func locateEnd(s string, n int) int {
	pattern := commentChar + " " + cutLine
	if strings.HasPrefix(s[:n], pattern) {
		return 0
	}
	if i := strings.Index(s[:n], "\n"+pattern); i >= 0 {
		return i + 1
	}
	return n
}

// ignoredLogMessageBytes is git's ignored_log_message_bytes.
func ignoredLogMessageBytes(buf string, n int) int {
	boc, bol := 0, 0
	inOldConflicts := false
	cutoff := locateEnd(buf, n)
	for bol < cutoff {
		next := cutoff
		if j := strings.IndexByte(buf[bol:cutoff], '\n'); j >= 0 {
			next = bol + j + 1
		}
		switch {
		case strings.HasPrefix(buf[bol:cutoff], commentChar) || buf[bol] == '\n':
			if boc == 0 {
				boc = bol
			}
		case strings.HasPrefix(buf[bol:], "Conflicts:\n"):
			inOldConflicts = true
			if boc == 0 {
				boc = bol
			}
		case inOldConflicts && buf[bol] == '\t':
		case boc != 0:
			boc = 0
			inOldConflicts = false
		}
		bol = next
	}
	if boc != 0 {
		return n - boc
	}
	return n - cutoff
}

func findEndOfLogMessage(s string) int {
	end := findPatchStart(s)
	return end - ignoredLogMessageBytes(s, end)
}

// findTrailerBlockStart is git's find_trailer_block_start on buf[:n].
func findTrailerBlockStart(buf string, n int) int {
	onlySpaces := true
	recognizedPrefix := false
	trailerLines, nonTrailerLines, possibleContinuation := 0, 0, 0

	s := 0
	for s < n {
		if strings.HasPrefix(buf[s:n], commentChar) {
			s = nextLine(buf[:n], s)
			continue
		}
		if isBlankLine(buf[s:n]) {
			break
		}
		s = nextLine(buf[:n], s)
	}
	endOfTitle := s

	for l := lastLine(buf, n); l >= endOfTitle; l = lastLine(buf, l) {
		bol := buf[l:n]
		if strings.HasPrefix(bol, commentChar) {
			nonTrailerLines += possibleContinuation
			possibleContinuation = 0
			if l == 0 {
				break
			}
			continue
		}
		if isBlankLine(bol) {
			if onlySpaces {
				if l == 0 {
					break
				}
				continue
			}
			nonTrailerLines += possibleContinuation
			if recognizedPrefix && trailerLines*3 >= nonTrailerLines {
				return nextLine(buf[:n], l)
			} else if trailerLines > 0 && nonTrailerLines == 0 {
				return nextLine(buf[:n], l)
			}
			return n
		}
		onlySpaces = false

		generated := false
		for _, p := range gitGeneratedPrefixes {
			if strings.HasPrefix(bol, p) {
				generated = true
				break
			}
		}
		if generated {
			trailerLines++
			possibleContinuation = 0
			recognizedPrefix = true
		} else {
			line := bol
			if j := strings.IndexByte(line, '\n'); j >= 0 {
				line = line[:j+1]
			}
			sep := findSeparator(line)
			if sep >= 1 && !isSpace(bol[0]) {
				trailerLines++
				possibleContinuation = 0
			} else if isSpace(bol[0]) {
				possibleContinuation++
			} else {
				nonTrailerLines++
				nonTrailerLines += possibleContinuation
				possibleContinuation = 0
			}
		}
		if l == 0 {
			break
		}
	}
	return n
}

// trailerInfo is git's trailer_info.
type trailerInfo struct {
	blankLineBefore bool
	start, end      int
	lines           []string // trailer block lines (continuations folded in), each without its final newline
}

func endsWithBlankLine(buf string, n int) bool {
	ll := lastLine(buf, n)
	if ll < 0 {
		return false
	}
	return isBlankLine(buf[ll:n])
}

func getTrailerInfo(s string) trailerInfo {
	end := findEndOfLogMessage(s)
	start := findTrailerBlockStart(s, end)
	info := trailerInfo{start: start, end: end, blankLineBefore: endsWithBlankLine(s, start)}
	block := s[start:end]
	var raw []string
	for len(block) > 0 {
		j := strings.IndexByte(block, '\n')
		if j < 0 {
			raw = append(raw, block)
			break
		}
		raw = append(raw, block[:j+1])
		block = block[j+1:]
	}
	lastIsTrailer := false
	for _, r := range raw {
		if lastIsTrailer && len(r) > 0 && isSpace(r[0]) {
			info.lines[len(info.lines)-1] += r
			continue
		}
		info.lines = append(info.lines, r)
		lastIsTrailer = findSeparator(r) >= 1
	}
	return info
}

// item is one entry of the trailer block: a trailer (tok != "") or a non-trailer line (tok == "", isTrailer false).
type item struct {
	isTrailer bool
	tok, val  string
}

func parseItems(info trailerInfo) []item {
	var out []item
	for _, l := range info.lines {
		if strings.HasPrefix(l, commentChar) {
			continue
		}
		sep := findSeparator(l)
		if sep >= 1 {
			out = append(out, item{isTrailer: true, tok: strings.TrimFunc(l[:sep], isSpaceRune), val: strings.TrimFunc(l[sep+1:], isSpaceRune)})
		} else {
			out = append(out, item{val: strings.TrimRight(l, "\n")})
		}
	}
	return out
}

func isSpaceRune(r rune) bool { return r < 128 && isSpace(byte(r)) }

func printItem(b *strings.Builder, it item) {
	if !it.isTrailer {
		b.WriteString(it.val)
		b.WriteByte('\n')
		return
	}
	tok := strings.TrimRightFunc(it.tok, isSpaceRune)
	if tok == "" {
		return
	}
	if strings.HasSuffix(tok, ":") {
		b.WriteString(it.tok + it.val + "\n")
		return
	}
	b.WriteString(it.tok + ": " + it.val + "\n")
}

func onlyTrailersOutput(message string) string {
	s := message
	info := getTrailerInfo(s)
	var b strings.Builder
	for _, it := range parseItems(info) {
		if it.isTrailer {
			printItem(&b, it)
		}
	}
	return b.String()
}

func parseTrailers(message string) []Trailer {
	var out []Trailer
	for _, line := range strings.Split(onlyTrailersOutput(message), "\n") {
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		out = append(out, Trailer{Key: strings.TrimSpace(line[:i]), Value: strings.TrimSpace(line[i+1:])})
	}
	return out
}

func tokenLenWithoutSeparator(tok string) int {
	n := len(tok)
	for n > 0 && !isAlnum(tok[n-1]) {
		n--
	}
	return n
}

func sameToken(a item, bTok string) bool {
	if !a.isTrailer {
		return false
	}
	al := tokenLenWithoutSeparator(a.tok)
	bl := tokenLenWithoutSeparator(bTok)
	m := al
	if bl < m {
		m = bl
	}
	return strings.EqualFold(a.tok[:m], bTok[:m])
}

func addTrailer(message, key, value string) string {
	s := message
	// git (2.47, the GIT-37 reference) reads a message without a final newline as if it had one.
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	info := getTrailerInfo(s)
	items := parseItems(info)

	// The --trailer argument, parsed as git does (token and value trimmed).
	arg := item{isTrailer: true, tok: strings.TrimFunc(key, isSpaceRune), val: strings.TrimFunc(value, isSpaceRune)}

	add := true
	for i := len(items) - 1; i >= 0; i-- {
		if !sameToken(items[i], arg.tok) {
			continue
		}
		// ifExists = addIfDifferentNeighbor; where = end: the neighbour is the last item.
		last := items[len(items)-1]
		if sameToken(last, arg.tok) && strings.EqualFold(last.val, arg.val) {
			add = false
		}
		break
	}
	if add {
		items = append(items, arg)
	}

	var b strings.Builder
	b.WriteString(s[:info.start])
	if !info.blankLineBefore {
		b.WriteByte('\n')
	}
	for _, it := range items {
		printItem(&b, it)
	}
	b.WriteString(s[info.end:])
	return strings.TrimSpace(b.String())
}

func encodeHistoryNote(m map[string][]string) string {
	if m == nil {
		m = map[string][]string{}
	}
	norm := make(map[string][]string, len(m))
	for k, v := range m {
		if v == nil {
			v = []string{}
		}
		norm[k] = v
	}
	b, _ := json.Marshal(norm) // map keys are sorted by encoding/json
	return string(b) + "\n"
}
