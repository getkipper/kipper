// Package deployhistory manages release history in an App annotation.
// The CLI, console API, and build controller share the same recording
// rules and retention limit.
package deployhistory

import (
	"encoding/json"
	"maps"
	"time"

	"github.com/getkipper/kipper/controller/pkg/labels"
)

const (
	// Annotation is the App annotation that holds the history as JSON.
	Annotation = labels.AnnoDeployHistory

	// MaxEntries limits the number of releases retained per App.
	MaxEntries = 10

	// PlaceholderImage stands in for a Git app's image until its first
	// successful build. History always skips this image.
	PlaceholderImage = "busybox:latest"

	// TriggerManual marks a release set from the CLI, the console or a manifest.
	TriggerManual = "manual"
)

// Entry describes one App release. Trigger identifies its source as build,
// webhook, manual, rollback, or promote:<environment>. Build names the Job
// that produced the image. Timestamp uses RFC 3339 and is empty when the
// release time is unknown.
type Entry struct {
	Revision  int    `json:"revision"`
	Image     string `json:"image"`
	Commit    string `json:"commit,omitempty"`
	Trigger   string `json:"trigger"`
	Timestamp string `json:"timestamp"`
	Build     string `json:"build,omitempty"`
}

// Load returns releases in stored order, newest first. It returns nil if
// the annotation is missing or cannot be decoded.
func Load(annotations map[string]string) []Entry {
	var history []Entry
	if err := json.Unmarshal([]byte(annotations[Annotation]), &history); err != nil {
		return nil
	}
	return history
}

// Record returns the updated annotations and the release revision. It copies
// the map only when history changes. Pass the previous App image as running,
// or an empty string for a new App.
//
// Before replacing an image, Record calls KeepRunning to preserve it for
// rollback. New releases get the next revision and the current time. History
// retains the newest MaxEntries releases.
//
// A repeated delivery, such as a webhook retry, reuses the newest revision
// when its image is still running and the image, commit, and build match.
// For an empty image or PlaceholderImage, Record preserves the previous
// image with KeepRunning and returns revision zero.
func Record(annotations map[string]string, running string, entry Entry) (map[string]string, int) {
	if entry.Image == "" || entry.Image == PlaceholderImage {
		return KeepRunning(annotations, running), 0
	}
	if history := Load(annotations); len(history) > 0 && running == entry.Image && history[0].Image == entry.Image &&
		history[0].Commit == entry.Commit && history[0].Build == entry.Build {
		return annotations, history[0].Revision
	}
	if running != entry.Image {
		annotations = KeepRunning(annotations, running)
	}
	entry.Timestamp = time.Now().Format(time.RFC3339)
	return add(annotations, entry)
}

// KeepRunning records the current image as a manual release with an unknown
// release time. It returns the original map if the image is empty, is
// PlaceholderImage, or matches the newest release. Otherwise it returns a
// copy with the new entry first, retaining at most MaxEntries releases.
func KeepRunning(annotations map[string]string, running string) map[string]string {
	if running == "" || running == PlaceholderImage {
		return annotations
	}
	if history := Load(annotations); len(history) > 0 && history[0].Image == running {
		return annotations
	}
	out, _ := add(annotations, Entry{Image: running, Trigger: TriggerManual})
	return out
}

// add assigns the next revision and returns it with a copy of the updated
// annotations. If encoding fails, it returns the original map and zero.
func add(annotations map[string]string, entry Entry) (map[string]string, int) {
	history := Load(annotations)
	entry.Revision = 1
	if len(history) > 0 {
		entry.Revision = history[0].Revision + 1
	}
	history = append([]Entry{entry}, history...)
	if len(history) > MaxEntries {
		history = history[:MaxEntries]
	}
	data, err := json.Marshal(history)
	if err != nil {
		return annotations, 0
	}
	out := maps.Clone(annotations)
	if out == nil {
		out = map[string]string{}
	}
	out[Annotation] = string(data)
	return out, entry.Revision
}
