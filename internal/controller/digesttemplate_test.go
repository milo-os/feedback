package controller

import (
	"bytes"
	htmltemplate "html/template"
	"os"
	"regexp"
	"strings"
	"testing"
	texttemplate "text/template"

	"sigs.k8s.io/yaml"
)

// digestTemplate is the part of config/milo/notification/feedback-digest.yaml
// these tests read.
type digestTemplate struct {
	Spec struct {
		Subject   string `json:"subject"`
		HTMLBody  string `json:"htmlBody"`
		TextBody  string `json:"textBody"`
		Variables []struct {
			Name     string `json:"name"`
			Required bool   `json:"required"`
			Type     string `json:"type"`
		} `json:"variables"`
	} `json:"spec"`
}

func loadDigestTemplate(t *testing.T) digestTemplate {
	t.Helper()
	raw, err := os.ReadFile("../../config/milo/notification/feedback-digest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var tmpl digestTemplate
	if err := yaml.Unmarshal(raw, &tmpl); err != nil {
		t.Fatal(err)
	}
	return tmpl
}

// fullDigest fills every slot of both lists and overflows each, so it
// produces every variable the operator can send.
func fullDigest() []any {
	var yours, following []digestLine
	for range DigestLines + 1 {
		yours = append(yours, digestLine{title: "Mine", note: "Released", url: "https://cloud.example.com/feedback/posts/p"})
		following = append(following, digestLine{title: "Theirs", note: "Released", url: "https://cloud.example.com/feedback/posts/q", shippedURL: "https://github.com/o/r/discussions/1"})
	}
	return digestVariables(yours, following, "https://cloud.example.com/feedback/mine", "https://cloud.example.com/account/notifications")
}

func varMap(vars []any) map[string]string {
	out := map[string]string{}
	for _, v := range vars {
		m := v.(map[string]any)
		out[m["name"].(string)] = m["value"].(string)
	}
	return out
}

// Milo refuses an Email with a variable its template doesn't declare, or
// without one it requires. Keep the template and the operator in step.
func TestDigestTemplateDeclaresEveryVariable(t *testing.T) {
	tmpl := loadDigestTemplate(t)
	declared := map[string]bool{}
	for _, v := range tmpl.Spec.Variables {
		declared[v.Name] = true
	}
	sent := varMap(fullDigest())
	for name := range sent {
		if !declared[name] {
			t.Errorf("the operator sends %s, which the template doesn't declare", name)
		}
	}
	for _, v := range tmpl.Spec.Variables {
		if v.Required && sent[v.Name] == "" {
			t.Errorf("the template requires %s, which the operator doesn't send", v.Name)
		}
		if _, ok := sent[v.Name]; !ok {
			t.Errorf("the template declares %s, which the operator never sends", v.Name)
		}
	}
}

// Milo also refuses a template that references a variable it doesn't
// declare, or that doesn't use a required one. This is the same check, by
// the same pattern Milo uses.
func TestDigestTemplateReferencesOnlyDeclaredVariables(t *testing.T) {
	tmpl := loadDigestTemplate(t)
	ref := regexp.MustCompile(`\{\{\s*\.([A-Za-z][A-Za-z0-9_]*)`)
	declared := map[string]bool{}
	for _, v := range tmpl.Spec.Variables {
		declared[v.Name] = true
	}
	for part, body := range map[string]string{"subject": tmpl.Spec.Subject, "htmlBody": tmpl.Spec.HTMLBody, "textBody": tmpl.Spec.TextBody} {
		used := map[string]bool{}
		for _, m := range ref.FindAllStringSubmatch(body, -1) {
			used[m[1]] = true
			if !declared[m[1]] {
				t.Errorf("%s references undeclared %s", part, m[1])
			}
		}
		if part == "subject" {
			continue
		}
		for _, v := range tmpl.Spec.Variables {
			if v.Required && !used[v.Name] {
				t.Errorf("%s doesn't use required %s", part, v.Name)
			}
		}
	}
}

// Rendered the way the email provider renders it, a digest with one line
// in each list shows both lines and no empty slots.
func TestDigestTemplateRenders(t *testing.T) {
	tmpl := loadDigestTemplate(t)
	vars := varMap(digestVariables(
		[]digestLine{{title: "Dark mode for invoices", note: "Not taken forward: Invoices are <PDFs>", url: "https://cloud.example.com/feedback/mine"}},
		[]digestLine{{title: "Object storage", note: "Released", url: "https://cloud.example.com/feedback/posts/p2", shippedURL: "https://github.com/o/r/discussions/7"}},
		"https://cloud.example.com/feedback/mine", "https://cloud.example.com/account/notifications"))
	data := map[string]any{}
	for k, v := range vars {
		data[k] = v
	}

	var html bytes.Buffer
	if err := htmltemplate.Must(htmltemplate.New("html").Parse(tmpl.Spec.HTMLBody)).Execute(&html, data); err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := texttemplate.Must(texttemplate.New("text").Parse(tmpl.Spec.TextBody)).Execute(&text, data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Your feedback", "Dark mode for invoices", "Invoices are &lt;PDFs&gt;", "Posts you follow", "Object storage", "What shipped", "https://cloud.example.com/account/notifications"} {
		if !strings.Contains(html.String(), want) {
			t.Errorf("HTML is missing %q", want)
		}
	}
	for _, want := range []string{"- Dark mode for invoices: Not taken forward: Invoices are <PDFs>", "- Object storage: Released", "What shipped: https://github.com/o/r/discussions/7"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text is missing %q", want)
		}
	}
	for _, body := range []string{html.String(), text.String()} {
		if strings.Contains(body, "<no value>") || strings.Count(body, "<li") > 2 {
			t.Errorf("empty slots were rendered:\n%s", body)
		}
	}
}
