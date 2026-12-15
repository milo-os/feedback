// Package triage holds the checks the operator runs on a new submission
// before staff see it.
package triage

import (
	"regexp"
	"strings"
)

// LikelySecurityIssue reports whether feedback sent through the general form
// reads like a vulnerability report, so staff move it to the security track
// instead of making it public.
//
// It runs inside the operator and calls nothing: the submission's text must
// not leave the operator before this has been decided, and a flagged
// submission is never sent to the AI gateway or any other outside service.
//
// It is a word match, not a judgement, and it leans towards flagging. A
// wrong flag costs staff a glance and keeps one submission away from the AI
// gateway; a missed one can put a vulnerability in a public issue. Staff
// still read every submission before deciding.
func LikelySecurityIssue(title, body string) bool {
	text := normalize(title + "\n" + body)
	if named.MatchString(text) {
		return true
	}
	// Something sensitive and a sign it got out, in one sentence or two
	// that follow each other ("I pasted my token. Now anyone can see it.").
	prev := ""
	for _, sentence := range sentences.Split(text, -1) {
		if strings.TrimSpace(sentence) == "" {
			continue
		}
		pair := prev + " " + sentence
		if sensitive.MatchString(pair) && exposure.MatchString(pair) {
			return true
		}
		prev = sentence
	}
	return false
}

// normalize lowers the text and straightens the quotes and dashes a phone or
// a word processor puts in, so "other users’ data" and "zero‑day" match.
func normalize(s string) string {
	return strings.NewReplacer(
		"’", "'", "‘", "'", "“", `"`, "”", `"`,
		"‑", "-", "–", "-", "—", "-", " ", " ",
	).Replace(strings.ToLower(s))
}

var sentences = regexp.MustCompile(`[.!?\n]+`)

// named matches text that names a vulnerability, an attack or the act of
// reporting one. Any one of these flags the submission.
var named = regexp.MustCompile(`\b(?:` + strings.Join([]string{
	// The words for it.
	`vulnerabilit(?:y|ies)`, `vulnerable`, `exploit(?:s|ed|able|ing)?`, `cve-\d{4}-\d+`,
	`zero[- ]?day`, `0[- ]?day`, `security (?:issue|bug|hole|flaw|risk|problem|concern|incident|breach|weakness)s?`,
	`insecure`, `(?:data|security) breach`, `attack(?:er|ers|s)?`, `malicious`, `hack(?:ed|er|ers|ing|able)?`,
	// Reporting one.
	`responsible disclosure`, `coordinated disclosure`, `bug bounty`, `bounty`, `pen(?:etration)?[- ]?test(?:s|ed|er|ing)?`,
	`proof[- ]of[- ]concept`, `poc`,
	// Classes of vulnerability.
	`xss`, `cross[- ]site scripting`, `csrf`, `cross[- ]site request forgery`, `ssrf`, `server[- ]side request forgery`,
	`sqli`, `(?:sql|command|code|script|html|header|template|prompt) injection`, `injection attack`,
	`inject(?:s|ed|ing)? (?:a |an |arbitrary |my |some )?(?:script|sql|code|html|javascript|js|header|payload|command)s?`,
	`rce`, `remote code execution`, `arbitrary code`, `privilege escalation`, `escalat(?:e|ed|es|ing) (?:my |their |the )?privileges?`,
	`(?:auth|authn|authz|authentication|authorization|authorisation|login|permission|access control|rbac|2fa|mfa|sso)[- ]bypass`,
	`bypass(?:es|ed|ing)? (?:the |our |your )?(?:auth|authn|authz|authentication|authorization|authorisation|login|permissions?|access controls?|rbac|2fa|mfa|sso|paywall|rate limits?)`,
	`(?:path|directory) traversal`, `idor`, `insecure direct object`, `open redirect`, `session (?:fixation|hijack\w*)`,
	`hijack(?:s|ed|ing)?`, `impersonat(?:e|ed|es|ing|ion)`, `account takeover`, `take over (?:an|another|any|someone's|other) accounts?`,
	`clickjacking`, `deseriali[sz]ation`, `xxe`, `request smuggling`, `cache poisoning`, `subdomain takeover`,
	`denial[- ]of[- ]service`, `ddos`,
	// Reaching what belongs to someone else.
	`(?:another|other|someone else's|any|every|all) (?:user|customer|org|organization|organisation|tenant|project|account)(?:'s|s'|s)? ` +
		`(?:data|resources?|secrets?|tokens?|keys?|credentials?|billing|invoices?|logs?|emails?|details|information|info|files?|projects?)`,
	`cross[- ]tenant`, `tenant isolation`,
	`without (?:being |having )?(?:logg(?:ed|ing) in|signed in|sign(?:ing)? in|authenticat(?:ed|ing|ion)|authori[sz](?:ed|ation)|permissions?|access|credentials)`,
	`unauthenticated`, `unauthori[sz]ed access`,
}, "|") + `)\b`)

// sensitive names something that must stay private; exposure says it got
// out or was reached. Close together they flag it; apart they are
// ordinary feedback ("let me rotate API keys", "the logs are hard to read").
var (
	sensitive = regexp.MustCompile(`\b(?:` + strings.Join([]string{
		`passwords?`, `passphrases?`, `secrets?`, `credentials?`, `creds`, `api[- ]?keys?`, `private keys?`, `access keys?`,
		`(?:access|refresh|bearer|session|auth|api|oauth|id|service account|personal access) tokens?`, `tokens?`, `jwts?`,
		`session cookies?`, `cookies?`, `ssh keys?`, `kubeconfigs?`, `client secrets?`, `signing keys?`,
		`personal (?:data|information|details)`, `pii`, `card numbers?`, `credit cards?`,
	}, "|") + `)\b`)
	exposure = regexp.MustCompile(`\b(?:` + strings.Join([]string{
		`leak(?:s|ed|ing|age)?`, `expos(?:e|es|ed|ing|ure)`, `disclos(?:e|es|ed|ing|ure)`, `plain[- ]?text`, `cleartext`, `clear text`,
		`unencrypted`, `not encrypted`, `visible to`, `readable by`, `(?:shown|show|shows|showing|printed|prints|logged|logs|appears?|appearing|returned|returns) in`,
		`in the (?:url|logs?|response|browser history|page source|query string|referer|referrer)`, `in (?:urls?|logs|responses)`,
		`steal(?:s|ing)?`, `stolen`, `can (?:see|read|view|get|access|download|list|dump)`, `could (?:see|read|view|get|access|download|list|dump)`,
		`able to (?:see|read|view|get|access|download|list|dump)`, `publicly`, `anyone can`, `still (?:works?|valid|active)`, `never expires?`, `not revoked`,
		`doesn't expire`, `does not expire`, `guess(?:able|ed|ing)?`, `brute[- ]?forc\w*`, `weak`, `reus(?:e|ed|able)`,
	}, "|") + `)\b`)
)
