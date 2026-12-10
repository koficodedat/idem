package runlog

import (
	"bytes"
	"io"
	"strings"
)

// DefaultBack is how much of the end of a log a Cursor starts with, so a person who looks at a running job sees where
// it is.
const DefaultBack = 8 << 10

// maxRead is the most a Cursor reads in one call. A job that writes faster than that is caught up on over the next calls.
const maxRead = Limit

// Cursor follows one job's log: each Next gives what the log gained since the call before, as clean whole lines. It
// reads through the same checks as Tail. A Cursor is for one goroutine.
type Cursor struct {
	Dir, Job string
	// Back is how many bytes of the end of the log the first read starts with; default DefaultBack.
	Back int

	off     int64
	started bool
}

// Next returns the new lines. A half line at the end of the log waits for its newline, unless final says the job is over:
// then it is returned as a line. An error from a log that is not there yet satisfies os.IsNotExist: look again later.
// A log that got shorter than the cursor's place was replaced (the run started over): the cursor starts at its top.
func (c *Cursor) Next(final bool) (string, error) {
	f, size, err := open(c.Dir, c.Job)
	if err != nil {
		return "", err
	}
	defer f.Close()
	skipPartial := false
	switch {
	case !c.started:
		c.started = true
		back := c.Back
		if back <= 0 {
			back = DefaultBack
		}
		if size > int64(back) {
			c.off, skipPartial = size-int64(back), true // the first line is probably cut in the middle
		}
	case size < c.off:
		c.off = 0
	}
	if _, err := f.Seek(c.off, io.SeekStart); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRead))
	if err != nil {
		return "", err
	}
	if skipPartial {
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			c.off += int64(i + 1)
			raw = raw[i+1:]
		}
	}
	end := bytes.LastIndexByte(raw, '\n') + 1
	if final && c.off+int64(len(raw)) >= size {
		end = len(raw) // the job is over: a last line without a newline is a line
	}
	c.off += int64(end)
	text := string(raw[:end])
	if text == "" {
		return "", nil
	}
	text = Clean(text)
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text, nil
}
