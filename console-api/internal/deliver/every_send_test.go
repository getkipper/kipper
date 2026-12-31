package deliver_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEveryOutboundSendGoesThroughThePrimitive checks for nearby delivery
// wrappers. The pattern catches direct calls but cannot prove nesting or
// identify transports passed as values. Add new transport names to the pattern.
func TestEveryOutboundSendGoesThroughThePrimitive(t *testing.T) {
	// Limit exceptions to specific functions that define or delegate a send
	// so other calls in the same file remain covered.
	definitions := map[string]map[string]bool{
		filepath.Join("mail", "mail.go"):               {"Send": true},
		filepath.Join("handlers", "slack.go"):          {"SendSlackAlert": true},
		filepath.Join("handlers", "email.go"):          {"Send": true},
		filepath.Join("handlers", "alert_delivery.go"): {"deliveryFor": true},
	}

	sends := regexp.MustCompile(`\b(mail\.Send|SendSlackAlert)\(`)

	// The companion test verifies that each accepted wrapper leads to
	// Bounded.
	wrappers := regexp.MustCompile(`(deliver\.Bounded|deliver\.Retry|\.attempt|\.perSend)\(`)

	root := filepath.Join("..", "..")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}

		rel, relErr := filepath.Rel(root, path)
		require.NoError(t, relErr)

		body, readErr := os.ReadFile(path) //nolint:gosec // walking this module's own source
		require.NoError(t, readErr)

		// A file can contain both wrapped and unwrapped sends. A
		// file-wide exemption previously hid an unwrapped send beside a
		// transport definition.
		for _, line := range enclosingLines(string(body), sends) {
			if wrappers.MatchString(line.enclosing) {
				continue
			}
			if definitions[rel][line.fn] {
				// The definition, or the closure a bounded caller invokes.
				continue
			}
			t.Errorf("%s:%d puts a message on the network outside deliver.Bounded, so it gets none of "+
				"the deadline, the detachment or the panic containment every other send has:\n    %s",
				rel, line.number, strings.TrimSpace(line.text))
		}
		return nil
	})
	require.NoError(t, err)
}

// sendSite is one call to a transport, with the function it sits in and the
// block around it.
type sendSite struct {
	number    int
	text      string
	fn        string
	enclosing string
}

// enclosingLines associates each matching line with its function and up to six
// preceding lines to look for a nearby wrapper.
func enclosingLines(body string, sends *regexp.Regexp) []sendSite {
	lines := strings.Split(body, "\n")
	fnAt := regexp.MustCompile(`^func (?:\([^)]*\) )?(\w+)`)

	var sites []sendSite
	fn := ""
	for i, line := range lines {
		if m := fnAt.FindStringSubmatch(line); m != nil {
			fn = m[1]
		}
		if !sends.MatchString(line) {
			continue
		}
		from := i - 6
		if from < 0 {
			from = 0
		}
		sites = append(sites, sendSite{
			number:    i + 1,
			text:      line,
			fn:        fn,
			enclosing: strings.Join(lines[from:i+1], "\n"),
		})
	}
	return sites
}

// TestTheAcceptedWrappersCallThePrimitive checks each link to Bounded so a
// wrapper cannot silently lose its deadline and panic recovery.
func TestTheAcceptedWrappersCallThePrimitive(t *testing.T) {
	for _, w := range []struct{ file, fn, calls string }{
		{"retry.go", "Retry", "Bounded("},
		{filepath.Join("..", "..", "handlers", "alert_delivery.go"), "attempt", "deliver.Retry("},
		{filepath.Join("..", "..", "security", "security.go"), "perSend", "deliver.Bounded("},
	} {
		body, err := os.ReadFile(w.file) //nolint:gosec // this module's own source
		require.NoError(t, err)

		fn := regexp.MustCompile(`(?s)func (?:\([^)]*\) )?` + w.fn + `\(.*?\n\}`).FindString(string(body))
		require.NotEmpty(t, fn, "%s no longer defines %s; the send check accepts a wrapper that is gone", w.file, w.fn)
		assert.Contains(t, fn, w.calls,
			"%s stopped calling the primitive, so every send it wraps quietly lost its deadline", w.fn)
	}
}
