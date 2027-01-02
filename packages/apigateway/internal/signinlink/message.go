package signinlink

import (
	"bytes"
	"fmt"
	htmltemplate "html/template"
	texttemplate "text/template"
	"time"
)

// Message is one email with equivalent plain text and HTML bodies.
type Message struct {
	Subject, Text, HTML string
}

const subject = "Sign in to Desirelines"

type content struct {
	Link        string
	RequestedAt string
}

var textBody = texttemplate.Must(texttemplate.New("text").Parse(`Sign in to Desirelines

Open this link to sign in:

{{.Link}}

Requested {{.RequestedAt}}. The link works once. If you asked for more than one, only the newest works.

Didn't ask for this? You can ignore this email. Nobody can sign in without the link, so don't forward it.
`))

// The styles are inline because some mail apps drop <style>. The ones in <style> only
// add dark mode. There are no images: many apps block them.
var htmlBody = htmltemplate.Must(htmltemplate.New("html").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<meta name="supported-color-schemes" content="light dark">
<title>Sign in to Desirelines</title>
<style>
:root { color-scheme: light dark; }
@media (prefers-color-scheme: dark) {
  .page { background: #160b2e !important; }
  .card { background: #1e1040 !important; border-color: #ff2ec4 #5c2370 #5c2370 !important; }
  .text { color: #f2eaff !important; }
  .muted { color: #c9b8e0 !important; }
}
</style>
</head>
<body class="page" style="margin:0;padding:0;background:#f4effb;">
<div style="display:none;max-height:0;overflow:hidden;">Your sign-in link, requested {{.RequestedAt}}.</div>
<table role="presentation" class="page" width="100%" cellpadding="0" cellspacing="0" style="background:#f4effb;">
<tr><td align="center" style="padding:32px 16px;">
<table role="presentation" class="card" width="100%" cellpadding="0" cellspacing="0" style="max-width:480px;background:#ffffff;border:1px solid #e4d8f2;border-top:4px solid #ff2ec4;border-radius:12px;">
<tr><td style="padding:32px;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:16px;line-height:24px;">
<p class="muted" style="margin:0 0 24px;color:#5b4a7d;font-weight:700;">Desirelines</p>
<h1 class="text" style="margin:0 0 24px;color:#160b2e;font-size:24px;line-height:32px;">Your sign-in link</h1>
<table role="presentation" cellpadding="0" cellspacing="0"><tr><td style="background:#ff2ec4;border-radius:8px;">
<a href="{{.Link}}" style="display:inline-block;padding:14px 32px;color:#160b2e;font-weight:700;text-decoration:none;">Sign in</a>
</td></tr></table>
<p class="text" style="margin:24px 0 0;color:#160b2e;">The link works once. If you asked for more than one, only the newest works.</p>
<p class="muted" style="margin:24px 0 0;color:#5b4a7d;font-size:14px;line-height:20px;">Requested {{.RequestedAt}}.</p>
<p class="muted" style="margin:8px 0 0;color:#5b4a7d;font-size:14px;line-height:20px;">Didn't ask for this? You can ignore this email. Nobody can sign in without the link, so don't forward it.</p>
</td></tr></table>
</td></tr></table>
</body>
</html>
`))

// newMessage includes the time so that people can tell which email is newest. It also
// stops Gmail from folding a second email away as a repeat of the first.
func newMessage(link string, at time.Time) (*Message, error) {
	values := content{Link: link, RequestedAt: at.UTC().Format("Jan 2 at 15:04:05 UTC")}
	var text, html bytes.Buffer
	if err := textBody.Execute(&text, values); err != nil {
		return nil, fmt.Errorf("write text body: %w", err)
	}
	if err := htmlBody.Execute(&html, values); err != nil {
		return nil, fmt.Errorf("write HTML body: %w", err)
	}
	return &Message{Subject: subject, Text: text.String(), HTML: html.String()}, nil
}
