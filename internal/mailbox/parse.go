package mailbox

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
)

// Parsed is the ticket-shaped view of one raw RFC 822 message.
type Parsed struct {
	MessageID     string
	InReplyTo     string
	From          string
	Subject       string
	BodyText      string
	ListID        string // List-Id header — mailing-list / automated sender marker
	AutoSubmitted string // Auto-Submitted header — automated submission marker
	Precedence    string // Precedence header — bulk/list/auto_reply marker
	Attachments   []Attachment
}

// Attachment is metadata only — bodies are not persisted (issue #23).
type Attachment struct {
	Filename string `json:"filename"`
	Size     int    `json:"size"`
}

// ParseMessage extracts the ticket fields from raw RFC 822 bytes.
// Bodies: first text/plain part wins (multipart walked depth-first);
// attachments: any filename-bearing part's metadata is noted.
func ParseMessage(data []byte) (Parsed, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return Parsed{}, fmt.Errorf("mail parse: %w", err)
	}
	p := Parsed{}
	if id := msg.Header.Get("Message-Id"); id != "" {
		p.MessageID = strings.Trim(id, "<> \t")
	}
	if id := msg.Header.Get("In-Reply-To"); id != "" {
		p.InReplyTo = strings.Trim(id, "<> \t")
	}
	if from, err := mail.ParseAddress(msg.Header.Get("From")); err == nil {
		p.From = from.Address
	}
	p.ListID = msg.Header.Get("List-Id")
	p.AutoSubmitted = msg.Header.Get("Auto-Submitted")
	p.Precedence = msg.Header.Get("Precedence")
	if subj := msg.Header.Get("Subject"); subj != "" {
		dec := mime.WordDecoder{}
		if s, err := dec.DecodeHeader(subj); err == nil {
			p.Subject = s
		} else {
			p.Subject = subj
		}
	}
	mt := msg.Header.Get("Content-Type")
	if mt == "" {
		mt = "text/plain; charset=utf-8"
	}
	baseType, params, _ := mime.ParseMediaType(mt)
	if baseType == "multipart/mixed" || baseType == "multipart/alternative" || baseType == "multipart/related" {
		p.walkMultipart(msg.Body, params["boundary"])
	} else {
		p.BodyText = readTextPart(msg.Body, params["charset"])
	}
	return p, nil
}

func (p *Parsed) walkMultipart(body io.Reader, boundary string) {
	if boundary == "" {
		return
	}
	mr := multipart.NewReader(body, boundary)
	for {
		part, err := mr.NextPart()
		if err != nil {
			return
		}
		ct := part.Header.Get("Content-Type")
		baseType, params, _ := mime.ParseMediaType(ct)
		disp := part.Header.Get("Content-Disposition")
		if filename := params["name"]; filename != "" || strings.HasPrefix(disp, "attachment") {
			fn := part.FileName()
			if fn == "" {
				fn = filename
			}
			n, _ := io.Copy(io.Discard, part)
			p.Attachments = append(p.Attachments, Attachment{Filename: fn, Size: int(n)})
			continue
		}
		if strings.HasPrefix(baseType, "multipart/") {
			p.walkMultipart(part, params["boundary"])
			continue
		}
		if baseType == "text/plain" && p.BodyText == "" {
			p.BodyText = readTextPart(part, params["charset"])
		}
	}
}

// readTextPart reads a text body, honoring the declared charset for the
// common non-UTF-8 cases (the mailbox is CN-heavy).
func readTextPart(r io.Reader, charset string) string {
	raw, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return ""
	}
	if dec := charsetDecoder(charset); dec != nil {
		if out, err := dec.NewDecoder().Bytes(raw); err == nil {
			return strings.TrimSpace(string(out))
		}
	}
	return strings.TrimSpace(string(raw))
}
