package mailbox

import "strings"

// Automated-notification heuristics (issue #28): machine-sent mail is
// tagged "notification" at ingest so the human support queue stays clean.
// Header-driven first (List-Id / Auto-Submitted / Precedence), then the
// sender localpart. Spam scoring in Classify keeps precedence over this.

var notificationTokens = map[string]bool{
    "noreply": true, "donotreply": true, "no_reply": true,
    "notifications": true, "notification": true,
    "notify": true, "mailer": true, "daemon": true, "postmaster": true,
    "bounce": true, "bounces": true, "alerts": true, "alert": true,
}

func IsNotification(p Parsed) bool {
    if p.AutoSubmitted != "" && !strings.EqualFold(p.AutoSubmitted, "no") {
        return true
    }
    if p.ListID != "" {
        return true
    }
    switch strings.ToLower(p.Precedence) {
    case "bulk", "list", "junk", "auto_reply":
        return true
    }
    local := strings.ToLower(p.From)
    if i := strings.LastIndex(local, "@"); i >= 0 {
        local = local[:i]
    }
    for _, tok := range strings.FieldsFunc(local, func(r rune) bool {
        return r == '.' || r == '_' || r == '-' || r == '+'
    }) {
        if notificationTokens[tok] {
            return true
        }
    }
    // Separator-squashed fallback catches composed forms like
    // do-not-reply / no.reply / donotreply.
    squash := strings.Map(func(r rune) rune {
        if r == '.' || r == '_' || r == '-' || r == '+' {
            return -1
        }
        return r
    }, local)
    return strings.Contains(squash, "noreply") || strings.Contains(squash, "donotreply")
}
