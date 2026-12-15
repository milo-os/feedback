package triage

import "testing"

func TestLikelySecurityIssue(t *testing.T) {
	for _, tc := range []struct {
		name, title, body string
		want              bool
	}{
		// Names a vulnerability or an attack.
		{"says vulnerability", "Vulnerability in the portal", "I found a problem.", true},
		{"xss", "XSS in project names", "A project named <script> runs on the list page.", true},
		{"sql injection", "Search breaks", "The search box looks open to SQL injection.", true},
		{"injects a script", "Odd names", "You can inject a script into the display name.", true},
		{"cve", "Old dependency", "The image ships a library with CVE-2026-12345.", true},
		{"auth bypass", "Login", "There's an authentication bypass on the reset page.", true},
		{"bypass the login", "Login", "I could bypass the login by editing the cookie.", true},
		{"other customers' data", "Billing page", "I can open other customers' invoices by changing the ID.", true},
		{"another org's secrets", "Odd", "The API returned another organization's secrets.", true},
		{"curly apostrophe", "Odd", "It showed another user’s tokens.", true},
		{"without logging in", "Dashboard", "The metrics page loads without logging in.", true},
		{"unauthenticated", "API", "Unauthenticated requests to the list endpoint succeed.", true},
		{"reporting one", "Disclosure", "Do you have a bug bounty? I have something to report.", true},
		{"privilege escalation", "Roles", "A viewer can escalate privileges to owner.", true},
		{"idor", "IDs", "Classic IDOR on the invoice download.", true},
		{"in the title only", "Security issue with invites", "See steps below.", true},
		{"upper case", "SSRF", "THE WEBHOOK TEST BUTTON FETCHES INTERNAL URLS", true},

		// Something sensitive that got out, in one sentence.
		{"token in the logs", "Logs", "My API token is printed in the logs after a failed deploy.", true},
		{"password in plain text", "Email", "The welcome email has my password in plain text.", true},
		{"secret exposed", "Env vars", "The client secret is exposed in the page source.", true},
		{"token still works", "Tokens", "A deleted token still works a day later.", true},
		{"anyone can read keys", "Keys", "Anyone can read the SSH keys of the project.", true},
		{"in the next sentence", "Oops", "I pasted my token into a ticket. It is now visible to everyone.", true},
		{"title and first line", "My API key", "It is shown in the page source.", true},

		// Ordinary feedback, some of it about the same nouns.
		{"wants key rotation", "Rotate API keys", "Let me rotate API keys from the CLI.", false},
		{"wants sso", "SSO", "Please add SSO with Okta for our team.", false},
		{"token ux", "Token page", "The token page should show when each token was last used.", false},
		{"password reset flow", "Password reset", "The password reset email took ten minutes to arrive.", false},
		{"logs are hard to read", "Logs", "The logs are hard to read on a phone.", false},
		{"sensitive and exposure words far apart", "Tokens", "Tokens need labels. The list gets long. The status page is visible to everyone on my team, which is great.", false},
		{"load balancer", "Load balancer status", "It stays on Programming and never says what it's waiting for.", false},
		{"permissions request", "Roles", "We need a billing-only role so finance can see invoices.", false},
		{"audit log request", "Audit log", "Show who changed a DNS record and when.", false},
		{"dependency injection", "SDK", "The Go SDK should support dependency injection for the HTTP client.", false},
		{"hackathon", "Event", "We used Datum at our hackathon and loved it.", false},
		{"attachment word", "Upload", "Attaching a screenshot of the error.", false},
		{"empty body words", "Idea", "Dark mode please", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LikelySecurityIssue(tc.title, tc.body); got != tc.want {
				t.Errorf("LikelySecurityIssue(%q, %q) = %v, want %v", tc.title, tc.body, got, tc.want)
			}
		})
	}
}
