package stream

import "bytes"

// NextLine returns the length of the first complete line in buf including its
// LF terminator, or 0 when more input is needed. At EOF a trailing line
// without terminator is returned whole.
func NextLine(buf []byte, atEOF bool) int {
	if i := bytes.IndexByte(buf, '\n'); i >= 0 {
		return i + 1
	}
	if atEOF {
		return len(buf)
	}
	return 0
}

// SplitLine separates a line from its terminator ("\n", "\r\n" or none).
func SplitLine(line []byte) (content, terminator []byte) {
	switch {
	case bytes.HasSuffix(line, []byte("\r\n")):
		return line[:len(line)-2], line[len(line)-2:]
	case bytes.HasSuffix(line, []byte("\n")):
		return line[:len(line)-1], line[len(line)-1:]
	}
	return line, nil
}
