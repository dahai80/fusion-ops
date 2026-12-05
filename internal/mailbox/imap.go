package mailbox

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Minimal IMAP4rev1 client over TLS — stdlib only (no IMAP package in the
// dependency set, and the poller needs just LOGIN/SELECT/SEARCH/FETCH).
// One sequential command at a time; literals are pulled out of the line
// stream as a side buffer so FETCH bodies parse deterministically.

type imapClient struct {
	conn net.Conn
	r    *bufio.Reader
	tagN int
}

func dialIMAP(host string, port int, timeout time.Duration) (*imapClient, error) {
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: timeout}, "tcp",
		net.JoinHostPort(host, strconv.Itoa(port)), &tls.Config{ServerName: host})
	if err != nil {
		return nil, fmt.Errorf("imap dial: %w", err)
	}
	cl := &imapClient{conn: c, r: bufio.NewReader(c)}
	if _, _, err := cl.rawLine(); err != nil {
		c.Close()
		return nil, fmt.Errorf("imap greeting: %w", err)
	}
	return cl, nil
}

func (c *imapClient) close() { _ = c.conn.Close() }

// rawLine reads one protocol line. An IMAP literal ({N} at end of line)
// is consumed into the returned literal buffer and the line remainder
// after the literal is appended to the text, so callers see one string.
func (c *imapClient) rawLine() (string, []byte, error) {
	var lit []byte
	ln, err := c.r.ReadString('\n')
	if err != nil {
		return "", nil, err
	}
	ln = strings.TrimRight(ln, "\r\n")
	if strings.HasSuffix(ln, "}") {
		if i := strings.LastIndex(ln, "{"); i >= 0 {
			if n, err := strconv.Atoi(ln[i+1 : len(ln)-1]); err == nil {
				lit = make([]byte, n)
				if _, err := readFull(c.r, lit); err != nil {
					return "", nil, err
				}
				rest, err := c.r.ReadString('\n')
				if err != nil {
					return "", nil, err
				}
				ln = ln[:i] + strings.TrimRight(rest, "\r\n")
			}
		}
	}
	return ln, lit, nil
}

func readFull(r *bufio.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// cmd issues one tagged command and returns the untagged response lines
// (literals dropped — only FETCH needs them, and it has its own loop).
func (c *imapClient) cmd(expectOK bool, format string, args ...any) ([]string, error) {
	c.tagN++
	tag := fmt.Sprintf("A%03d", c.tagN)
	fmt.Fprintf(c.conn, "%s %s\r\n", tag, fmt.Sprintf(format, args...))
	var untagged []string
	for {
		ln, _, err := c.rawLine()
		if err != nil {
			return nil, fmt.Errorf("imap read: %w", err)
		}
		if strings.HasPrefix(ln, tag+" ") {
			if expectOK && !strings.Contains(ln, " OK") {
				return untagged, fmt.Errorf("imap command failed: %s", ln)
			}
			return untagged, nil
		}
		untagged = append(untagged, ln)
	}
}

func (c *imapClient) login(user, pass string) error {
	_, err := c.cmd(true, "LOGIN %q %q", user, pass)
	return err
}

// selectInbox returns the mailbox UIDVALIDITY.
func (c *imapClient) selectInbox() (int64, error) {
	lines, err := c.cmd(true, "SELECT INBOX")
	if err != nil {
		return 0, err
	}
	for _, ln := range lines {
		if i := strings.Index(ln, "[UIDVALIDITY "); i >= 0 {
			rest := ln[i+len("[UIDVALIDITY "):]
			if j := strings.IndexAny(rest, "] "); j > 0 {
				if v, err := strconv.ParseInt(rest[:j], 10, 64); err == nil {
					return v, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("imap: UIDVALIDITY not found in SELECT response")
}

// searchUIDs returns message UIDs greater than `after`.
func (c *imapClient) searchUIDs(after int64) ([]int64, error) {
	lines, err := c.cmd(true, "UID SEARCH UID %d:*", after+1)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, ln := range lines {
		if !strings.HasPrefix(ln, "* SEARCH") {
			continue
		}
		for _, f := range strings.Fields(strings.TrimPrefix(ln, "* SEARCH")) {
			if v, err := strconv.ParseInt(f, 10, 64); err == nil && v > after {
				out = append(out, v)
			}
		}
	}
	return out, nil
}

// RawMessage is one fetched message: UID + headers/body bytes + internal date.
type RawMessage struct {
	UID      int64
	Internal time.Time
	Data     []byte
}

// fetchUIDs fetches full messages (BODY.PEEK[] = \Seen untouched). Drives
// rawLine directly: a FETCH response is one line ending in "{N}", the
// message literal, then the closing paren of the response list.
func (c *imapClient) fetchUIDs(uids []int64) ([]RawMessage, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	c.tagN++
	tag := fmt.Sprintf("A%03d", c.tagN)
	fmt.Fprintf(c.conn, "%s UID FETCH %s (UID INTERNALDATE BODY.PEEK[])\r\n", tag, uidSet(uids))
	var out []RawMessage
	for {
		ln, lit, err := c.rawLine()
		if err != nil {
			return nil, fmt.Errorf("imap fetch read: %w", err)
		}
		if strings.HasPrefix(ln, tag+" ") {
			if !strings.Contains(ln, " OK") {
				return nil, fmt.Errorf("imap fetch failed: %s", ln)
			}
			return out, nil
		}
		if !strings.HasPrefix(ln, "* ") || !strings.Contains(ln, "FETCH") || lit == nil {
			continue
		}
		m := RawMessage{Data: lit}
		if i := strings.Index(ln, "UID "); i >= 0 {
			if v, err := strconv.ParseInt(strings.Fields(ln[i+4:])[0], 10, 64); err == nil {
				m.UID = v
			}
		}
		if q := strings.IndexByte(ln, '"'); q >= 0 {
			if end := strings.IndexByte(ln[q+1:], '"'); end > 0 {
				if t, err := time.Parse("2006-01-02 15:04:05 -0700", ln[q+1:q+1+end]); err == nil {
					m.Internal = t
				}
			}
		}
		out = append(out, m)
	}
}

// uidSet renders an IMAP sequence set: 1:3,7,9.
func uidSet(uids []int64) string {
	parts := make([]string, 0, len(uids))
	for i := 0; i < len(uids); {
		j := i
		for j+1 < len(uids) && uids[j+1] == uids[j]+1 {
			j++
		}
		if j > i {
			parts = append(parts, fmt.Sprintf("%d:%d", uids[i], uids[j]))
		} else {
			parts = append(parts, strconv.FormatInt(uids[i], 10))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}
