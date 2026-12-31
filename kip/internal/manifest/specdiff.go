package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// ChangeKind is what an apply would do to one field.
type ChangeKind int

const (
	Added ChangeKind = iota
	Changed
	Cleared
	Reset
)

func (k ChangeKind) String() string {
	switch k {
	case Added:
		return "added"
	case Changed:
		return "changed"
	case Reset:
		return "reset to default"
	default:
		return "cleared"
	}
}

// Change is one field an apply would touch.
type Change struct {
	Path string
	Kind ChangeKind
	// Live and New contain truncated display text, not parseable values.
	Live string
	New  string
}

// maxRenderedValue keeps a diff line readable. A value longer than this is
// worth knowing the shape of rather than the whole of.
const maxRenderedValue = 60

// DiffSpec reports sorted field changes when replacing live with desired.
// For omitted fields, CRD defaults distinguish unchanged values from resets;
// fields without defaults are reported as cleared. Preserved paths are skipped
// because apply carries them forward.
func DiffSpec(live, desired map[string]interface{}, preserved []string, defaults map[string]interface{}) []Change {
	keep := make(map[string]struct{}, len(preserved))
	for _, p := range preserved {
		keep[p] = struct{}{}
	}
	var out []Change
	diffInto(&out, "", live, desired, keep, defaults)
	out = append(out, removedLinks(live, desired)...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func diffInto(out *[]Change, prefix string, live, desired map[string]interface{}, keep map[string]struct{}, defaults map[string]interface{}) {
	for _, k := range sortedKeys(live, desired) {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if _, skip := keep[path]; skip {
			continue
		}

		liveVal, inLive := live[k]
		newVal, inNew := desired[k]

		liveMap, liveIsMap := liveVal.(map[string]interface{})
		newMap, newIsMap := newVal.(map[string]interface{})

		if def, declared := defaults[path]; declared && inLive && !inNew {
			if sameValue(liveVal, def) {
				continue // admission puts it straight back
			}
			*out = append(*out, Change{Path: path, Kind: Reset, Live: display(path, liveVal), New: display(path, def)})
			continue
		}

		switch {
		// Two maps: recurse, so a change reads as route.redirectFrom rather
		// than as the whole route block being different.
		case liveIsMap && newIsMap:
			diffInto(out, path, liveMap, newMap, keep, defaults)
		// The manifest drops a whole block. Report the leaves inside it: an
		// operator needs to know which values go, not that "route" changed.
		case liveIsMap && !inNew:
			// The whole block goes, so nothing inside it takes a default:
			// admission does not rebuild an absent parent because a child
			// declares one.
			if _, meaningful := presenceIsTheValue[path]; meaningful && len(liveMap) == 0 {
				*out = append(*out, Change{Path: path, Kind: Cleared, Live: "{}"})
				continue
			}
			diffInto(out, path, liveMap, map[string]interface{}{}, keep, nil)
		case newIsMap && !inLive:
			if _, meaningful := presenceIsTheValue[path]; meaningful && len(newMap) == 0 {
				*out = append(*out, Change{Path: path, Kind: Added, New: "{}"})
				continue
			}
			diffInto(out, path, map[string]interface{}{}, newMap, keep, defaults)
		case inLive && !inNew:
			*out = append(*out, Change{Path: path, Kind: Cleared, Live: display(path, liveVal)})
		case !inLive && inNew:
			*out = append(*out, Change{Path: path, Kind: Added, New: display(path, newVal)})
		default:
			if !sameValue(liveVal, newVal) {
				*out = append(*out, Change{Path: path, Kind: Changed, Live: display(path, liveVal), New: display(path, newVal)})
			}
		}
	}
}

// presenceIsTheValue lists blocks whose presence alone means something, so
// dropping one is a clear even when nothing is set inside it.
var presenceIsTheValue = map[string]struct{}{
	"stopped": {},
}

func sortedKeys(a, b map[string]interface{}) []string {
	seen := map[string]struct{}{}
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sameValue reports whether two spec values are equal, on the whole value
// rather than on what is displayed for it.
//
// Display must not decide equality, and this used to. render truncates at 60
// runes, so two values sharing a long prefix compared equal and the diff
// reported no change while apply replaced the field anyway. It also flattens:
// a one-element slice holding "a, b" renders exactly like a two-element slice
// holding "a" and "b".
//
// JSON is the canonical form because it is what both sides came from and it
// settles the type question for free: a manifest is YAML, so its numbers arrive
// as float64, while the API server answers int64, and Go marshals a whole float
// without a fractional part. So 3000 is 3000 whichever type carries it, without
// a rule saying so.
func sameValue(a, b interface{}) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		// Nothing in a spec should fail to marshal. If one does, treat the two
		// as different rather than silently equal: a spurious "changed" line is
		// recoverable, a missed clear is not.
		return false
	}
	return bytes.Equal(ja, jb)
}

// hidden stands in for a value that is not printed.
const hidden = "(value hidden)"

// redacted marks the place in a URL something was taken out of, so a reader can
// tell a scrubbed URL from one that never carried anything.
const redacted = "***"

// ScrubURLCredential redacts HTTP(S) userinfo, query and fragment while
// keeping the scheme, host and path readable. Usernames may themselves be tokens.
// Other schemes pass through. Parse failures are hidden only when the input
// contains both :// and @.
func ScrubURLCredential(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		// Only something that looked like a URL with an authority could have
		// been carrying userinfo. A scp-style remote has no "://" and its
		// username is the remote's convention.
		if strings.Contains(raw, "://") && strings.Contains(raw, "@") {
			return hidden
		}
		return raw
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return raw
	}
	if parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" {
		return raw
	}

	hadUser := parsed.User != nil
	parsed.User = nil
	if parsed.RawQuery != "" {
		parsed.RawQuery = redacted
	}
	if parsed.Fragment != "" {
		parsed.Fragment = redacted
		parsed.RawFragment = ""
	}
	out := parsed.String()
	if hadUser {
		// Marked by hand rather than through url.User, which would
		// percent-encode the marker and leave a line nobody can read.
		out = strings.Replace(out, "://", "://"+redacted+"@", 1)
	}
	return out
}

// printable are the spec paths whose values are printed. Everything else is
// named and hidden.
//
// This is an allowlist because the other way round does not converge. A spec
// carries arbitrary operator text — an environment variable, a build argument,
// a command line, a function's source, an element of some array a later CRD
// adds — and a list of the places a credential can hide grew by two or three
// every time somebody looked. A list of the places one cannot hide is short,
// and a field added tomorrow is withheld until somebody decides otherwise,
// which is the direction to be wrong in.
//
// The path is what the warning is for. Knowing that route.rateLimit was 100 is
// a nicety; knowing that spec.env.DATABASE_URL is about to go is the point.
var printable = map[string]struct{}{
	// Workload shape.
	"image": {}, "replicas": {}, "port": {}, "runtime": {},
	"schedule": {}, "storage": {}, "size": {}, "type": {},
	"version": {}, "noSecurityHeaders": {}, "source.handler": {}, "tls": {}, "consistentBackups": {},

	// Resources, on every kind that carries them.
	"resources.cpuRequest": {}, "resources.cpuLimit": {},
	"resources.memoryRequest": {}, "resources.memoryLimit": {},
	"resources.profile":      {},
	"git.buildResources.cpu": {}, "git.buildResources.memory": {},

	"health.type": {}, "health.path": {}, "health.port": {},
	"health.startupTimeoutSeconds": {}, "health.timeoutSeconds": {},
	"liveness.path": {},

	// Stop. Who stopped the app is withheld: it is a person's name or address.
	"stopped.reason": {}, "stopped.forMigration": {},

	// Scaling.
	"autoscale.enabled": {}, "autoscale.minReplicas": {}, "autoscale.maxReplicas": {},
	"autoscale.cpuTarget": {}, "autoscale.memoryTarget": {},

	// Routing. route.path is absent on purpose: an unguessable prefix is a
	// documented way to protect a webhook, so it is the operator's secret as
	// often as it is their layout.
	"route.host": {}, "route.group": {}, "route.rateLimit": {},
	"route.noSecurityHeaders": {}, "route.requireApiKey": {},
	"route.noInstanceHeader": {}, "route.redirectFrom": {},

	// Build inputs that name rather than carry.
	"git.branch": {}, "git.context": {}, "git.dockerfilePath": {},
	"git.credentialsSecret": {},
}

// display renders a value for a person to read, hides it, or scrubs it.
//
// Some spec values are the operator's own text and can carry a credential
// outright: an environment variable holding a token, a build argument passed a
// token, a command line with a password on it, a git URL with one in its
// userinfo. kip warns about exactly that when one is set. Printing them here
// would put them into terminal scrollback and, in a GitOps job, into durable CI
// logs, so the path is named and the value is not.
//
// A git URL is the exception worth making: the host and repository are most of
// why the line is there, so only the userinfo goes.
func display(path string, v interface{}) string {
	if path == "git.url" {
		if u, ok := v.(string); ok {
			return render(ScrubURLCredential(u))
		}
		return hidden
	}
	if _, ok := printable[path]; ok {
		return render(v)
	}
	return hidden
}

// render turns a value into one short line, for a person to read. It is never
// the basis of a comparison — see sameValue.
func render(v interface{}) string {
	var s string
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		s = t
	case []interface{}:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = render(e)
		}
		s = "[" + strings.Join(parts, ", ") + "]"
	case float64:
		// YAML gives numbers as float64 and the API server gives int64. Render
		// a whole float as an integer so the two agree.
		if t == float64(int64(t)) {
			s = fmt.Sprintf("%d", int64(t))
		} else {
			s = fmt.Sprintf("%v", t)
		}
	default:
		s = fmt.Sprintf("%v", t)
	}
	// Runes, not bytes. Slicing a UTF-8 string by byte can cut a character in
	// half, and these values carry hostnames and env values that are not all
	// ASCII.
	if r := []rune(s); len(r) > maxRenderedValue {
		return string(r[:maxRenderedValue-1]) + "…"
	}
	return s
}

// Clears returns the changes that take away a value the manifest does not
// carry, whether they remove it outright or put the cluster's default in its
// place. Both lose what the operator set, and neither was asked for.
func Clears(changes []Change) []Change {
	var out []Change
	for _, c := range changes {
		if c.Kind == Cleared || c.Kind == Reset {
			out = append(out, c)
		}
	}
	return out
}

// removedLinks marks individual removals as clears so apply requires --force
// even when diffInto reports the links list as changed.
func removedLinks(live, desired map[string]interface{}) []Change {
	liveLinks, inLive := live["links"].([]interface{})
	desiredLinks, inDesired := desired["links"].([]interface{})
	if !inLive || !inDesired {
		return nil
	}
	key := func(l interface{}) string {
		m, _ := l.(map[string]interface{})
		return fmt.Sprint(m["namespace"], "/", m["app"])
	}
	kept := make(map[string]bool, len(desiredLinks))
	for _, l := range desiredLinks {
		kept[key(l)] = true
	}
	var out []Change
	for _, l := range liveLinks {
		if k := key(l); !kept[k] {
			out = append(out, Change{Path: "links", Kind: Cleared, Live: k})
		}
	}
	return out
}
