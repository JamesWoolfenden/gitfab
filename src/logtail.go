package gitfab

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

const (
	// maxLogBytes caps how much of a log is read when the whole log is
	// requested (tail <= 0).
	maxLogBytes = 4 << 20
	// maxLogLine caps the bytes kept from any single line in tail mode, so one
	// enormous line cannot exhaust memory.
	maxLogLine = 64 << 10
	// truncatedLineMarker is appended to a line cut at maxLogLine.
	truncatedLineMarker = " ...[line truncated]"
)

// printLogTail writes the log read from r to out, each line indented and passed
// through clean (sanitising, timestamp stripping, ...).
//
// With tail > 0 only the LAST tail lines of the whole log are shown. The body is
// streamed and only a ring of the last tail lines is retained, so memory stays
// bounded however large the log is, and the lines shown are the true end of the
// log (the part that matters for a failure). The "... (last N lines)" marker is
// printed only when earlier lines were dropped. Lines longer than maxLogLine are
// cut and marked. Trailing blank lines are ignored, CRLF endings are accepted,
// and a final line without a newline is kept.
//
// With tail <= 0 behaviour is unchanged from before: the whole log up to
// maxLogBytes is read and printed.
//
// A read error is returned without printing anything.
func printLogTail(out io.Writer, r io.Reader, tail int, clean func(string) string) error {
	return printLogTailUntil(out, r, tail, clean, nil)
}

// printLogTailUntil is printLogTail that stops reading at the first raw line
// for which stop returns true (that line and everything after it are left
// out). A nil stop reads to the end.
func printLogTailUntil(out io.Writer, r io.Reader, tail int, clean func(string) string, stop func(string) bool) error {
	if stop != nil {
		r = untilLine(r, stop)
	}
	if tail <= 0 {
		body, err := io.ReadAll(io.LimitReader(r, maxLogBytes))
		if err != nil {
			return err
		}
		for _, l := range strings.Split(strings.TrimRight(string(body), "\n"), "\n") {
			fmt.Fprintf(out, "  %s\n", clean(l))
		}
		return nil
	}

	br := bufio.NewReaderSize(r, 64<<10)
	ring := make([]string, 0, min(tail, 1024))
	next := 0 // slot to overwrite once the ring is full (= oldest line)
	dropped := 0
	push := func(l string) {
		if len(ring) < tail {
			ring = append(ring, l)
			return
		}
		ring[next] = l
		next = (next + 1) % tail
		dropped++
	}
	blanks := 0 // pending empty lines; only kept if a non-empty line follows
	for {
		l, ok, err := readCappedLine(br)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if l == "" {
			blanks++
			continue
		}
		// A run longer than tail would only overwrite itself, so cap the pushes
		// (the line pushed below then overwrites one, so dropped is still set).
		for n := min(blanks, tail); n > 0; n-- {
			push("")
		}
		blanks = 0
		push(l)
	}
	if dropped > 0 {
		fmt.Fprintf(out, "  %s... (last %d lines)%s\n", colDim, tail, colReset)
	}
	for i := range ring {
		fmt.Fprintf(out, "  %s\n", clean(ring[(next+i)%len(ring)]))
	}
	return nil
}

// readCappedLine reads one line (without its line ending) keeping at most
// maxLogLine bytes of it; the rest of an over-long line is consumed and
// discarded and the kept part ends with truncatedLineMarker. ok is false at EOF
// when no more data remains. It does not use bufio.Scanner, whose token limit
// would abort on a long line.
func readCappedLine(br *bufio.Reader) (line string, ok bool, err error) {
	var buf []byte
	truncated := false
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			ok = true
		}
		piece := strings.TrimSuffix(string(chunk), "\n") // copy: chunk aliases the reader buffer
		if room := maxLogLine - len(buf); len(piece) > room {
			piece, truncated = piece[:room], true
		}
		buf = append(buf, piece...)
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil && rerr != io.EOF {
			return "", false, rerr
		}
		break
	}
	if !ok {
		return "", false, nil
	}
	line = string(buf)
	if truncated {
		return line + truncatedLineMarker, true, nil
	}
	return strings.TrimSuffix(line, "\r"), true, nil
}

// untilLine returns a reader that yields r's lines up to, not including, the
// first line for which stop returns true.
func untilLine(r io.Reader, stop func(string) bool) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			l, ok, err := readCappedLine(br)
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			if !ok || stop(l) {
				pw.Close()
				return
			}
			if _, err := io.WriteString(pw, l+"\n"); err != nil {
				return
			}
		}
	}()
	return pr
}
