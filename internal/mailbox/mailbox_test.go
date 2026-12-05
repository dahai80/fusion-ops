package mailbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dahai80/fusion-ops/internal/testutil"
)

const sampleMail = "From: Alice <alice@example.com>\r\n" +
	"To: support@fusion-mlx.cn\r\n" +
	"Subject: =?utf-8?B?6aG16Z2i55m95bGP?=\r\n" +
	"Message-ID: <m1@example.com>\r\n" +
	"Date: Fri, 4 Dec 2026 10:00:00 +0800\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"接口报错了，请帮忙看下。\r\n"

func TestParseMessageExtractsTicketFields(t *testing.T) {
	p, err := ParseMessage([]byte(sampleMail))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.MessageID != "m1@example.com" {
		t.Errorf("message id = %q", p.MessageID)
	}
	if p.From != "alice@example.com" {
		t.Errorf("from = %q", p.From)
	}
	if p.Subject != "页面白屏" {
		t.Errorf("subject = %q", p.Subject)
	}
	if !strings.Contains(p.BodyText, "报错") {
		t.Errorf("body = %q", p.BodyText)
	}
}

func TestParseMultipartWithAttachment(t *testing.T) {
	raw := "From: b@example.com\r\nMessage-ID: <m2@example.com>\r\n" +
		"Subject: hi\r\nContent-Type: multipart/mixed; boundary=BOUND\r\n\r\n" +
		"--BOUND\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
		"body text here\r\n" +
		"--BOUND\r\nContent-Type: application/pdf; name=\"spec.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"spec.pdf\"\r\n\r\n" +
		"PDFDATA\r\n" +
		"--BOUND--\r\n"
	p, err := ParseMessage([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.BodyText != "body text here" {
		t.Errorf("body = %q", p.BodyText)
	}
	if len(p.Attachments) != 1 || p.Attachments[0].Filename != "spec.pdf" || p.Attachments[0].Size != 7 {
		t.Errorf("attachments = %+v", p.Attachments)
	}
}

func TestClassifyRules(t *testing.T) {
	if got := Classify("限时优惠 免费领取", "click here unsubscribe"); len(got) != 1 || got[0] != "spam" {
		t.Errorf("spam = %v", got)
	}
	if got := Classify("想了解价格", "希望购买"); len(got) != 1 || got[0] != "sales" {
		t.Errorf("sales = %v", got)
	}
	if got := Classify("页面报错", "接口 500 崩溃"); len(got) != 1 || got[0] != "bug" {
		t.Errorf("bug = %v", got)
	}
	if got := Classify("你好", "想了解产品"); got != nil {
		t.Errorf("plain inquiry = %v, want none", got)
	}
}

func TestIsNotificationHeuristics(t *testing.T) {
    cases := []struct {
        name string
        p    Parsed
        want bool
    }{
        {"noreply sender", Parsed{From: "noreply@npmjs.com"}, true},
        {"dashed localpart", Parsed{From: "do-not-reply@service.example.com"}, true},
        {"list id header", Parsed{From: "someone@list.example.com", ListID: "Digest for list@example.com"}, true},
        {"auto submitted", Parsed{From: "bot@example.com", AutoSubmitted: "auto-generated"}, true},
        {"auto submitted no", Parsed{From: "human@example.com", AutoSubmitted: "no"}, false},
        {"bulk precedence", Parsed{From: "news@example.com", Precedence: "bulk"}, true},
        {"human sender", Parsed{From: "alice@example.com"}, false},
        {"prefix hit only", Parsed{From: "alertmanager-prod@example.com"}, false},
    }
    for _, c := range cases {
        if got := IsNotification(c.p); got != c.want {
            t.Errorf("%s: IsNotification = %v, want %v", c.name, got, c.want)
        }
    }
}

func TestIngestTagsNotification(t *testing.T) {
    pool := testutil.Fresh(t)
    ctx := context.Background()
    raw := "From: npm <noreply@npmjs.com>\r\nMessage-ID: <n1@npmjs.com>\r\n" +
        "Subject: You've been invited\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
        "Accept the invitation.\r\n"
    if n, err := ingest(ctx, pool, "support", RawMessage{UID: 6, Internal: time.Now(), Data: []byte(raw)}); err != nil || n != 1 {
        t.Fatalf("ingest: n=%d err=%v", n, err)
    }
    var tags []string
    if err := pool.QueryRow(ctx,
        `SELECT tags FROM support_tickets WHERE message_id = 'n1@npmjs.com'`).Scan(&tags); err != nil {
        t.Fatalf("ticket row: %v", err)
    }
    if len(tags) != 1 || tags[0] != "notification" {
        t.Errorf("tags = %v, want [notification]", tags)
    }
}

func TestIngestDedupsByMessageID(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	m := RawMessage{UID: 5, Internal: time.Now(), Data: []byte(sampleMail)}
	n1, err := ingest(ctx, pool, "support", m)
	if err != nil || n1 != 1 {
		t.Fatalf("first ingest: n=%d err=%v", n1, err)
	}
	n2, err := ingest(ctx, pool, "support", m)
	if err != nil || n2 != 0 {
		t.Fatalf("replay: n=%d err=%v", n2, err)
	}
	var tags []string
	if err := pool.QueryRow(ctx,
		`SELECT tags FROM support_tickets WHERE message_id = 'm1@example.com'`).Scan(&tags); err != nil {
		t.Fatalf("ticket row: %v", err)
	}
	if len(tags) != 1 || tags[0] != "bug" {
		t.Errorf("tags = %v, want [bug]", tags)
	}
}

func TestCursorRoundtrip(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	if _, uid, err := loadCursor(ctx, pool, "support"); err != nil || uid != 0 {
		t.Fatalf("empty cursor: %d %v", uid, err)
	}
	if err := saveCursor(ctx, pool, "support", 42, 99); err != nil {
		t.Fatalf("save: %v", err)
	}
	validity, uid, err := loadCursor(ctx, pool, "support")
	if err != nil || validity != 42 || uid != 99 {
		t.Fatalf("roundtrip: %d %d %v", validity, uid, err)
	}
}

func TestUIDSetRendering(t *testing.T) {
	got := uidSet([]int64{1, 2, 3, 7, 9, 10})
	if got != "1:3,7,9:10" {
		t.Errorf("uidSet = %q", got)
	}
}
