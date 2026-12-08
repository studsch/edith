package main

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"
)

const (
	edithVersion   = "0.0.1"
	edithTabStop   = 8
	edithQuitTimes = 3
)

var errQuit = errors.New("quit")

type Key int
type Highlight uint8

const (
	keyNone Key = 0
	keyEsc  Key = '\x1b'

	backspace = 127

	arrowLeft Key = iota + 1000
	arrowRight
	arrowUp
	arrowDown
	delKey
	homeKey
	endKey
	pageUp
	pageDown

	hlHighlightNumbers = 1 << 0
	hlHighlightStrings = 1 << 1

	hlNormal Highlight = iota
	hlComment
	hlMlComment
	hlKeyword1
	hlKeyword2
	hlString
	hlNumber
	hlMatch
)

func ctrlKey(key byte) Key {
	// 0b0001_1111
	return Key(key & 0x1f)
}

func isControl(c byte) bool {
	return c < 32 || c == 127
}

type eRow struct {
	idx           int
	chars         string
	render        string
	hl            []Highlight
	hlOpenComment bool
}

type editorSyntax struct {
	filetype              string
	filematch             []string
	keywords              []string
	singlelineCommetStart string
	multilineCommentStart string
	multilineCommentEnd   string
	flags                 int
}

type editor struct {
	fd            int
	rowOffset     int
	colOffset     int
	screenRows    int
	screenCols    int
	cx            int
	cy            int
	rx            int
	rows          []eRow
	dirty         bool
	quitTimes     int
	filename      string
	statusMsg     string
	statusMsgTime time.Time
	syntax        *editorSyntax
}

func newEditor(fd int) (*editor, error) {
	rows, cols, err := getWindowSize(fd)
	if err != nil {
		return nil, err
	}
	e := &editor{
		fd:         fd,
		screenRows: rows - 2,
		screenCols: cols,
		quitTimes:  edithQuitTimes,
	}
	return e, nil
}

// filetypes

// why not hashmap? key - file extension
var hldb = []editorSyntax{
	{
		filetype:              "go",
		filematch:             []string{".go"},
		singlelineCommetStart: "//",
		multilineCommentStart: "/*",
		multilineCommentEnd:   "*/",
		keywords: []string{ // thanks to AI
			"break", "default", "func", "interface", "select", "case", "defer",
			"go", "map", "struct", "chan", "else", "goto", "package", "switch",
			"const", "fallthrough", "if", "range", "type", "continue", "for",
			"import", "return", "var",
			"bool|", "byte|", "rune|", "int|", "int8|", "int16|", "int32|", "int64|",
			"uint|", "uint8|", "uint16|", "uint32|", "uint64|", "uintptr|",
			"float32|", "float64|", "complex64|", "complex128|",
			"string|", "error|", "any|", "true|", "false|", "nil|", "iota|",
		},
		flags: hlHighlightNumbers | hlHighlightStrings,
	},
}

// terminal

// NOTE: Modern terminals (like Ghostty) use the `CSI u` protocol, sending escape sequences (like \x1b[109;5u) for `Ctrl+M` / `Ctrl+I` instead of legacy \r (13) or \t (9)
func enableRawMode(fd int) (func(), error) {
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}

	restore := func() {
		_ = term.Restore(fd, oldState)
	}

	return restore, nil
}

func startKeyReader() (<-chan byte, <-chan error) {
	keys := make(chan byte)
	errs := make(chan error, 1)

	go func() {
		defer close(keys)
		buf := make([]byte, 1)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				errs <- err
				return
			}
			if n == 1 {
				keys <- buf[0]
			}
		}
	}()

	return keys, errs
}

func (e *editor) readSeqByte(keys <-chan byte, errs <-chan error) (byte, bool, error) {
	select {
	case b, ok := <-keys:
		if !ok {
			return 0, false, errors.New("input channel closed")
		}
		return b, true, nil
	case err := <-errs:
		return 0, false, err
	case <-time.After(2 * time.Millisecond):
		return 0, false, nil
	}
}

func (e *editor) readKey(keys <-chan byte, errs <-chan error) (Key, error) {
	var c byte
	select {
	case key, ok := <-keys:
		if !ok {
			return keyNone, errors.New("input channel closed")
		}
		c = key
	case err := <-errs:
		return keyNone, err
	case <-time.After(100 * time.Millisecond):
		return keyNone, nil
	}

	if c == '\x1b' {
		seq0, ok, err := e.readSeqByte(keys, errs)
		if err != nil || !ok {
			return keyEsc, err
		}

		seq1, ok, err := e.readSeqByte(keys, errs)
		if err != nil || !ok {
			return keyEsc, err
		}

		switch seq0 {
		case '[':
			if seq1 >= '0' && seq1 <= '9' {
				seq2, ok, err := e.readSeqByte(keys, errs)
				if err != nil || !ok {
					return keyEsc, err
				}

				if seq2 == '~' {
					switch seq1 {
					case '1', '7':
						return homeKey, nil
					case '3':
						return delKey, nil
					case '4', '8':
						return endKey, nil
					case '5':
						return pageUp, nil
					case '6':
						return pageDown, nil
					}
				}
			} else {
				switch seq1 {
				case 'A':
					return arrowUp, nil
				case 'B':
					return arrowDown, nil
				case 'C':
					return arrowRight, nil
				case 'D':
					return arrowLeft, nil
				case 'H':
					return homeKey, nil
				case 'F':
					return endKey, nil
				}
			}
		case 'O':
			switch seq1 {
			case 'H':
				return homeKey, nil
			case 'F':
				return endKey, nil
			}
		}

		return keyEsc, nil
	}

	return Key(c), nil
}

func getWindowSize(fd int) (rows, cols int, err error) {
	w, h, err := term.GetSize(fd)
	if err != nil {
		return 0, 0, fmt.Errorf("get terminal size: %w", err)
	}
	if w == 0 {
		return 0, 0, fmt.Errorf("terminal width is 0")
	}
	if h == 0 {
		return 0, 0, fmt.Errorf("terminal height is 0")
	}
	return h, w, nil
}

// syntax highlighting

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isSeparator(c byte) bool {
	return c == ' ' || c == '\t' || c == '\x00' || strings.IndexByte(",.()+-/*=~%<>[];", c) != -1
}

func (e *editor) updateSyntax(row *eRow) {
	row.hl = make([]Highlight, len(row.render))

	if e.syntax == nil {
		return
	}

	keywords := e.syntax.keywords
	scs := e.syntax.singlelineCommetStart
	mcs := e.syntax.multilineCommentStart
	mce := e.syntax.multilineCommentEnd

	prevSep := true
	var inString byte
	inComment := row.idx > 0 && e.rows[row.idx-1].hlOpenComment

	i := 0
	for i < len(row.render) {
		c := row.render[i]

		prevHl := hlNormal
		if i > 0 {
			prevHl = row.hl[i-1]
		}

		if scs != "" && inString == 0 {
			if strings.HasPrefix(row.render[i:], scs) {
				for j := i; j < len(row.render); j++ {
					row.hl[j] = hlComment
				}
				break
			}
		}

		if mcs != "" && mce != "" && inString == 0 {
			if inComment {
				row.hl[i] = hlMlComment
				if strings.HasPrefix(row.render[i:], mce) {
					for j := i; j < i+len(mce); j++ {
						row.hl[j] = hlMlComment
					}
					i += len(mce)
					inComment = false
					prevSep = true
					continue
				}
				i += 1
				continue
			} else if strings.HasPrefix(row.render[i:], mcs) {
				for j := i; j < i+len(mcs); j++ {
					row.hl[j] = hlMlComment
				}
				i += len(mcs)
				inComment = true
				continue
			}
		}

		if e.syntax.flags&hlHighlightStrings != 0 {
			if inString != 0 {
				row.hl[i] = hlString

				if c == '\\' && i+1 < len(row.render) {
					row.hl[i+1] = hlString
					i += 2
					continue
				}

				if c == inString {
					inString = 0
				}
				i += 1
				prevSep = true
				continue
			} else if c == '"' || c == '\'' {
				inString = c
				row.hl[i] = hlString
				i += 1
				continue
			}
		}

		if e.syntax.flags&hlHighlightNumbers != 0 {
			if (isDigit(c) && (prevSep || prevHl == hlNumber)) || (c == '.' && prevHl == hlNumber) {
				row.hl[i] = hlNumber
				i += 1
				prevSep = false
				continue
			}
		}

		if prevSep {
			foundKw := false
			for _, kw := range keywords {
				kw2 := strings.HasSuffix(kw, "|")
				if kw2 {
					kw = strings.TrimSuffix(kw, "|")
				}

				kwLen := len(kw)
				if strings.HasPrefix(row.render[i:], kw) && (i+kwLen == len(row.render) || isSeparator(row.render[i+kwLen])) {
					hlType := hlKeyword1
					if kw2 {
						hlType = hlKeyword2
					}

					for j := i; j < i+kwLen; j++ {
						row.hl[j] = hlType
					}

					i += kwLen
					foundKw = true
					break
				}
			}

			if foundKw {
				prevSep = false
				continue
			}
		}

		prevSep = isSeparator(c)
		i += 1
	}

	changed := row.hlOpenComment != inComment
	row.hlOpenComment = inComment
	if changed && row.idx+1 < len(e.rows) {
		e.updateSyntax(&e.rows[row.idx+1])
	}
}

func (e *editor) selectSyntaxHighlight() {
	e.syntax = nil
	if e.filename == "" {
		return
	}

	ext := filepath.Ext(e.filename)
	for i := range hldb {
		entry := &hldb[i]
		for _, pattern := range entry.filematch {
			isExt := strings.HasPrefix(pattern, ".")
			if (isExt && ext != "" && ext == pattern) || (!isExt && strings.Contains(e.filename, pattern)) {
				e.syntax = entry
				for fileRow := range e.rows {
					e.updateSyntax(&e.rows[fileRow])
				}
				return
			}
		}
	}
}

func (e *editor) syntaxToColor(hl Highlight) int {
	switch hl {
	case hlNumber:
		return 31
	case hlKeyword2:
		return 32
	case hlKeyword1:
		return 33
	case hlMatch:
		return 34
	case hlString:
		return 35
	case hlComment, hlMlComment:
		return 36
	default:
		return 37
	}
}

// row operations

func (e *editor) rowCxToRx(row *eRow, cx int) int {
	rx := 0
	for i := range cx {
		if row.chars[i] == '\t' {
			rx += (edithTabStop - 1) - (rx % edithTabStop)
		}
		rx += 1
	}
	return rx
}

func (e *editor) rowRxToCx(row *eRow, rx int) int {
	curRx, cx := 0, 0
	for cx = 0; cx < len(row.chars); cx++ {
		if row.chars[cx] == '\t' {
			curRx += (edithTabStop - 1) - (curRx % edithTabStop)
		}
		curRx += 1

		if curRx > rx {
			return cx
		}
	}
	return cx
}

func (e *editor) updateRow(row *eRow) {
	var sb strings.Builder
	sb.Grow(len(row.chars))

	idx := 0
	for i := range len(row.chars) {
		if row.chars[i] == '\t' {
			sb.WriteByte(' ')
			idx += 1
			for idx%edithTabStop != 0 {
				sb.WriteByte(' ')
				idx += 1
			}
		} else {
			sb.WriteByte(row.chars[i])
			idx += 1
		}
	}

	row.render = sb.String()

	e.updateSyntax(row)
}

func (e *editor) insertRow(at int, s string) {
	if at < 0 || at > len(e.rows) {
		return
	}

	newRow := eRow{idx: at, chars: s}
	e.rows = slices.Insert(e.rows, at, newRow)

	for i := at + 1; i < len(e.rows); i++ {
		e.rows[i].idx = i
	}

	e.updateRow(&e.rows[at])
	e.dirty = true
}

func (e *editor) delRow(at int) {
	if at < 0 || at >= len(e.rows) {
		return
	}
	e.rows = slices.Delete(e.rows, at, at+1)

	for i := at; i < len(e.rows); i++ {
		e.rows[i].idx = i
	}

	e.dirty = true
}

func (e *editor) rowInsertChar(row *eRow, at int, c byte) {
	if at < 0 || at > len(row.chars) {
		at = len(row.chars)
	}
	row.chars = row.chars[:at] + string(c) + row.chars[at:]
	e.updateRow(row)
	e.dirty = true
}

func (e *editor) rowAppendString(row *eRow, s string) {
	row.chars += s
	e.updateRow(row)
	e.dirty = true
}

func (e *editor) rowDelChar(row *eRow, at int) {
	if at < 0 || at >= len(row.chars) {
		return
	}
	row.chars = row.chars[:at] + row.chars[at+1:]
	e.updateRow(row)
	e.dirty = true
}

// editor operations

func (e *editor) insertChar(c byte) {
	if e.cy == len(e.rows) {
		e.insertRow(len(e.rows), "")
	}
	e.rowInsertChar(&e.rows[e.cy], e.cx, c)
	e.cx += 1
}

func (e *editor) insertNewLine() {
	if e.cx == 0 {
		e.insertRow(e.cy, "")
	} else {
		e.insertRow(e.cy+1, e.rows[e.cy].chars[e.cx:])

		row := &e.rows[e.cy]
		row.chars = row.chars[:e.cx]
		e.updateRow(row)
	}

	e.cy += 1
	e.cx = 0
}

func (e *editor) delChar() {
	if e.cy == len(e.rows) {
		return
	}
	if e.cx == 0 && e.cy == 0 {
		return
	}

	row := &e.rows[e.cy]
	if e.cx > 0 {
		e.rowDelChar(row, e.cx-1)
		e.cx -= 1
	} else {
		e.cx = len(e.rows[e.cy-1].chars)
		e.rowAppendString(&e.rows[e.cy-1], row.chars)
		e.delRow(e.cy)
		e.cy -= 1
	}
}

// file i/o
func (e *editor) rowsTostring() string {
	var sb strings.Builder

	totalLen := 0
	for _, row := range e.rows {
		totalLen += len(row.chars) + 1
	}
	sb.Grow(totalLen)

	for _, row := range e.rows {
		sb.WriteString(row.chars)
		sb.WriteByte('\n')
	}

	return sb.String()
}

func (e *editor) open(filename string) error {
	e.filename = filename
	e.selectSyntaxHighlight()

	file, err := os.Open(filename)
	if err != nil {
		return fmt.Errorf("open file %q: %w", filename, err)
	}
	defer file.Close()

	sc := bufio.NewScanner(file)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		e.insertRow(len(e.rows), line)
	}

	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan file %q: %w", filename, err)
	}

	e.dirty = false

	return nil
}

func (e *editor) save(keys <-chan byte, errs <-chan error) error {
	if e.filename == "" {
		filename, ok, err := e.prompt("Save as: %s (ESC to cancel)", nil, keys, errs)
		if err != nil {
			return err
		}
		if !ok {
			e.setStatusMessage("Save aborted")
			return nil
		}
		e.filename = filename
		e.selectSyntaxHighlight()
	}

	content := e.rowsTostring()
	if err := os.WriteFile(e.filename, []byte(content), 0644); err != nil {
		e.setStatusMessage("Can't save! I/O error: %v", err)
		return nil
	}

	e.dirty = false
	e.setStatusMessage("%d bytes written to disk", len(content))

	return nil
}

func (e *editor) find(keys <-chan byte, errs <-chan error) error {
	savedCx := e.cx
	savedCy := e.cy
	savedColOffset := e.colOffset
	savedRowOffset := e.rowOffset

	lastMatch := -1
	direction := 1

	savedHlLine := -1
	var savedHl []Highlight

	onKey := func(query string, key Key) {
		if savedHlLine != -1 && savedHl != nil {
			copy(e.rows[savedHlLine].hl, savedHl)
			savedHlLine = -1
			savedHl = nil
		}

		if key == '\r' || key == keyEsc {
			lastMatch = -1
			direction = 1
			return
		}

		switch key {
		case arrowRight, arrowDown:
			direction = 1
		case arrowLeft, arrowUp:
			direction = -1
		default:
			lastMatch = -1
			direction = 1
		}

		if lastMatch == -1 {
			direction = 1
		}

		current := lastMatch
		for range len(e.rows) {
			current += direction

			if current == -1 {
				current = len(e.rows) - 1
			} else if current == len(e.rows) {
				current = 0
			}

			row := &e.rows[current]
			if matchIdx := strings.Index(row.render, query); matchIdx != -1 {
				lastMatch = current
				e.cy = current
				e.cx = e.rowRxToCx(row, matchIdx)
				e.rowOffset = len(e.rows)

				savedHlLine = current
				savedHl = slices.Clone(row.hl)
				for i := matchIdx; i < matchIdx+len(query); i++ {
					row.hl[i] = hlMatch
				}

				break
			}

		}
	}

	_, ok, err := e.prompt("Search: %s (Use ESC/Arrows/Enter)", onKey, keys, errs)
	if err != nil {
		return err
	}
	if !ok {
		e.cx = savedCx
		e.cy = savedCy
		e.colOffset = savedColOffset
		e.rowOffset = savedRowOffset
	}

	return nil
}

// output

func clearScreen() error {
	// put cursor at the top-left corner
	// <esc>[1;1H (rows and cols are numbered starting at 1, not 0)
	if _, err := os.Stdout.WriteString("\x1b[2J\x1b[H"); err != nil {
		return err
	}
	return nil

}

func (e *editor) scroll() {
	e.rx = 0
	if e.cy < len(e.rows) {
		e.rx = e.rowCxToRx(&e.rows[e.cy], e.cx)
	}

	if e.cy < e.rowOffset {
		e.rowOffset = e.cy
	}
	if e.cy >= e.rowOffset+e.screenRows {
		e.rowOffset = e.cy - e.screenRows + 1
	}
	if e.rx < e.colOffset {
		e.colOffset = e.rx
	}
	if e.rx >= e.colOffset+e.screenCols {
		e.colOffset = e.rx - e.screenCols + 1
	}
}

func (e *editor) drawRows(sb *strings.Builder) error {
	for y := range e.screenRows {
		fileRow := y + e.rowOffset
		if fileRow >= len(e.rows) {
			if len(e.rows) == 0 && y == e.screenRows/3 {
				welcome := fmt.Sprintf("EDITH editor -- version %s", edithVersion)
				if len(welcome) > e.screenCols {
					welcome = welcome[:e.screenCols]
				}
				padding := (e.screenCols - len(welcome)) / 2
				if padding > 0 {
					sb.WriteString("~")
					padding -= 1
				}
				if padding > 0 {
					sb.WriteString(strings.Repeat(" ", padding))
				}
				sb.WriteString(welcome)
			} else {
				sb.WriteString("~")
			}
		} else {
			line := e.rows[fileRow].render
			hl := e.rows[fileRow].hl

			if e.colOffset < len(line) {
				line = line[e.colOffset:]
				hl = hl[e.colOffset:]
			} else {
				line = ""
				hl = nil
			}

			if len(line) > e.screenCols {
				line = line[:e.screenCols]
				hl = hl[:e.screenCols]
			}

			currentColor := -1
			for i := range len(line) {
				if isControl(line[i]) {
					sym := byte('?')
					if line[i] <= 26 {
						sym = '@' + line[i]
					}
					sb.WriteString("\x1b[7m")
					sb.WriteByte(sym)
					sb.WriteString("\x1b[m")

					if currentColor != -1 {
						fmt.Fprintf(sb, "\x1b[%dm", currentColor)
					}
				} else if hl[i] == hlNormal {
					if currentColor != -1 {
						sb.WriteString("\x1b[39m")
						currentColor = -1
					}
					sb.WriteByte(line[i])
				} else {
					color := e.syntaxToColor(hl[i])
					if color != currentColor {
						currentColor = color
						fmt.Fprintf(sb, "\x1b[%dm", color)
					}
					sb.WriteByte(line[i])
				}
			}
			sb.WriteString("\x1b[39m")
		}

		sb.WriteString("\x1b[K")
		sb.WriteString("\r\n")
	}
	return nil
}

func (e *editor) drawStatusBar(sb *strings.Builder) {
	sb.WriteString("\x1b[7m")

	name := e.filename
	if name == "" {
		name = "[No Name]"
	}
	if len(name) > 20 {
		name = name[:20]
	}

	modified := ""
	if e.dirty {
		modified = "(modified)"
	}

	ft := "no ft"
	if e.syntax != nil {
		ft = e.syntax.filetype
	}

	status := fmt.Sprintf("%s - %d lines %s", name, len(e.rows), modified)
	rstatus := fmt.Sprintf("%s | %d/%d", ft, e.cy+1, len(e.rows))

	if len(status) > e.screenCols {
		status = status[:e.screenCols]
	}
	sb.WriteString(status)

	currLen := len(status)
	for currLen < e.screenCols {
		if e.screenCols-currLen == len(rstatus) {
			sb.WriteString(rstatus)
			break
		}
		sb.WriteString(" ")
		currLen++
	}

	sb.WriteString("\x1b[m")
	sb.WriteString("\r\n")
}

func (e *editor) drawMessageBar(sb *strings.Builder) {
	sb.WriteString("\x1b[K")

	msg := e.statusMsg
	if len(msg) > e.screenCols {
		msg = msg[:e.screenCols]
	}
	if msg != "" && time.Since(e.statusMsgTime) < 5*time.Second {
		sb.WriteString(msg)
	}
}

func (e *editor) refreshScreen() error {
	e.scroll()

	var sb strings.Builder
	sb.Grow(e.screenRows * 16)

	sb.WriteString("\x1b[?25l")
	sb.WriteString("\x1b[H")

	if err := e.drawRows(&sb); err != nil {
		return fmt.Errorf("draw rows: %w", err)
	}
	e.drawStatusBar(&sb)
	e.drawMessageBar(&sb)

	fmt.Fprintf(
		&sb, "\x1b[%d;%dH",
		(e.cy-e.rowOffset)+1, (e.rx-e.colOffset)+1,
	)
	sb.WriteString("\x1b[?25h")

	if _, err := os.Stdout.WriteString(sb.String()); err != nil {
		return err
	}
	return nil
}

func (e *editor) setStatusMessage(format string, args ...any) {
	e.statusMsg = fmt.Sprintf(format, args...)
	e.statusMsgTime = time.Now()
}

// input

func (e *editor) prompt(
	p string,
	callback func(query string, key Key),
	keys <-chan byte,
	errs <-chan error,
) (string, bool, error) {
	buf := ""

	for {
		e.setStatusMessage(p, buf)
		if err := e.refreshScreen(); err != nil {
			return "", false, err
		}

		c, err := e.readKey(keys, errs)
		if err != nil {
			return "", false, err
		}

		if c == keyNone {
			continue
		}

		switch c {
		case delKey, ctrlKey('h'), backspace:
			if len(buf) > 0 {
				buf = buf[:len(buf)-1]
			}
		case keyEsc:
			e.setStatusMessage("")
			if callback != nil {
				callback(buf, c)
			}
			return "", false, nil
		case '\r':
			if len(buf) > 0 {
				e.setStatusMessage("")
				if callback != nil {
					callback(buf, c)
				}
				return buf, true, nil
			}
		default:
			if c >= 32 && c <= 126 {
				buf += string(byte(c))
			}
		}

		if callback != nil {
			callback(buf, c)
		}
	}
}

func (e *editor) moveCursor(key Key) {
	var row *eRow
	if e.cy < len(e.rows) {
		row = &e.rows[e.cy]
	}

	switch key {
	case arrowLeft:
		if e.cx != 0 {
			e.cx -= 1
		} else if e.cy > 0 {
			e.cy -= 1
			e.cx = len(e.rows[e.cy].chars)
		}
	case arrowRight:
		if row != nil && e.cx < len(row.chars) {
			e.cx += 1
		} else if row != nil && e.cx == len(row.chars) {
			e.cy += 1
			e.cx = 0
		}
	case arrowUp:
		if e.cy != 0 {
			e.cy -= 1
		}
	case arrowDown:
		if e.cy != len(e.rows) {
			e.cy += 1
		}
	}

	rowLen := 0
	if e.cy < len(e.rows) {
		rowLen = len(e.rows[e.cy].chars)
	}
	if e.cx > rowLen {
		e.cx = rowLen
	}
}

func (e *editor) processKeypress(keys <-chan byte, errs <-chan error) error {
	c, err := e.readKey(keys, errs)
	if err != nil {
		return err
	}

	if c == keyNone {
		return nil
	}

	switch c {
	case '\r':
		e.insertNewLine()
	case ctrlKey('q'):
		if e.dirty && e.quitTimes > 0 {
			e.setStatusMessage(
				"WARNING!!! File has unsaved changes. Press Ctrl-Q %d more times to quit.",
				e.quitTimes,
			)
			e.quitTimes -= 1
			return nil
		}
		return errQuit
	case ctrlKey('s'):
		if err := e.save(keys, errs); err != nil {
			return err
		}
	case homeKey:
		e.cx = 0
	case endKey:
		if e.cy < len(e.rows) {
			e.cx = len(e.rows[e.cy].chars)
		}
	case ctrlKey('f'):
		if err := e.find(keys, errs); err != nil {
			return err
		}
	case backspace, ctrlKey('h'), delKey:
		if c == delKey {
			e.moveCursor(arrowRight)
		}
		e.delChar()
	case pageUp, pageDown:
		if c == pageUp {
			e.cy = e.rowOffset
		} else {
			e.cy = min(e.rowOffset+e.screenRows-1, len(e.rows))
		}

		for range e.screenRows {
			switch c {
			case pageUp:
				e.moveCursor(arrowUp)
			case pageDown:
				e.moveCursor(arrowDown)
			}
		}
	case arrowUp, arrowDown, arrowLeft, arrowRight:
		e.moveCursor(c)
	case ctrlKey('l'), keyEsc:
	default:
		if c >= 32 && c <= 126 {
			e.insertChar(byte(c))
		}
	}

	e.quitTimes = edithQuitTimes

	return nil
}

func main() {
	logFile, err := os.OpenFile("app.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		panic(err)
	}
	defer logFile.Close()

	handler := slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelInfo})
	slog.SetDefault(slog.New(handler))

	fd := int(os.Stdin.Fd())
	restore, err := enableRawMode(fd)
	if err != nil {
		slog.Error("enable raw mode", "error", err)
		return
	}
	defer restore()
	defer func() {
		_ = clearScreen()
	}()

	editor, err := newEditor(fd)
	if err != nil {
		slog.Error("init editor", "error", err)
		return
	}

	if len(os.Args) >= 2 {
		if err := editor.open(os.Args[1]); err != nil {
			slog.Error("open file", "error", err)
			return
		}
	}
	editor.setStatusMessage("HELP: Ctrl-S = save | Ctrl-Q = quit | Ctrl-F = find")

	keys, errs := startKeyReader()

	for {
		if err := editor.refreshScreen(); err != nil {
			slog.Error("refresh screen", "error", err)
			break
		}

		if err := editor.processKeypress(keys, errs); err != nil {
			if errors.Is(err, errQuit) {
				break
			}
			slog.Error("editor loop", "error", err)
			break
		}
	}
}
