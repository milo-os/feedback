package similar

import (
	"strings"
	"testing"
)

func TestQuery(t *testing.T) {
	for _, c := range []struct{ name, title, body, want string }{
		{"what it is about, not its filler words",
			"Record Terms of Service acceptance at sign-up and ask again on new revisions", "",
			"record terms service acceptance sign-up ask revisions"},
		{"the body joins the title, without repeats",
			"I would like wildcard hostnames", "A wildcard hostname on my load   balancers, please.",
			"wildcard hostnames load balancers"},
		{"names and words stay whole", "Support Node.js status and C++", "", "support node.js status c++"},
		{"other alphabets count", "Prüfung für Zonen", "", "prüfung für zonen"},
		{"a draft that says nothing yet", "I would like to", "be able to", ""},
		{"nothing at all", "", "", ""},
	} {
		if got := Query(c.title, c.body); got != c.want {
			t.Errorf("%s: Query() = %q, want %q", c.name, got, c.want)
		}
	}
	// Only the start of a long body counts, cut between characters.
	if got := Query("Probes", strings.Repeat("é", 250)+" zebra"); got != "probes "+strings.Repeat("é", 200) {
		t.Errorf("long body: %q", got)
	}
	many := strings.Repeat("x", 3)
	for i := range 30 {
		many += " word" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "x"
	}
	if got := len(strings.Fields(Query(many, ""))); got != maxKeywords {
		t.Errorf("a long draft searches for %d words, want %d", got, maxKeywords)
	}
}

func TestMatches(t *testing.T) {
	const terms = "Record Terms of Service acceptance at sign-up and ask again on new revisions"
	for _, c := range []struct {
		title, body, post string
		want              bool
	}{
		// What search returned on staging for drafts no post covers.
		{terms, "", "Enable AI Edge from DNS Record", false},
		{terms, "", "Publish @datum-cloud/datum-ui Storybook", false},
		{terms, "", "Global Server Load Balancing (GSLB) for Traffic Management", false},
		{"Slack alerts for failed deploys", "Tell my team in Slack when a deploy fails, with a link to the logs.", "Incident Management Process for Datum Cloud", false},
		{"Slack alerts for failed deploys", "Tell my team in Slack when a deploy fails, with a link to the logs.", "Migrate Community Slack connector from Vercel to K8s", false},
		{"Object storage for files and backups", "I want an object storage service to keep files and backups.", "Restructure Projects navigation around service categories", false},

		// Posts about the same thing, however they are worded.
		{terms, "", "Record acceptance of the Terms of Service", true},
		{"Health and readiness probes for instances", "Traffic should wait for readiness probes.", "Instance health & readiness probes", true},
		{"Looking glass for network diagnostics", "A looking glass to run ping and traceroute.", "Looking Glass for Edge Network Diagnostics", true},
		{"Object storage for files and backups", "I want an object storage service to keep files and backups.", `Introduce Datum "Object Storage" service`, true},
		{"wildcard hostnames on a load balancer", "", "Wildcard hostnames on ALBs", true},

		// A neighbour that shares one word of several.
		{"wildcard hostnames on a load balancer", "", "Custom Hostnames on Gateways", false},

		// Two words in common are too few when the title has more to say.
		{"Network service quota per project", "Raise the limit.", "Restructure network service navigation around product categories", false},

		// One word is all there is to go on.
		{"Wildcards", "Please.", "Wildcard hostnames on ALBs", true},
		{"Wildcards", "Please.", "Custom hostnames", false},
		{"I would like to", "", "Custom hostnames", false},
		{"Wildcards", "", "", false},
	} {
		if got := Matches(c.title, c.body, c.post); got != c.want {
			t.Errorf("Matches(%q, %q, %q) = %v, want %v", c.title, c.body, c.post, got, c.want)
		}
	}
}
