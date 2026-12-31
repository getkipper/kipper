package deployhistory

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func images(annotations map[string]string) []string {
	var out []string
	for _, e := range Load(annotations) {
		out = append(out, fmt.Sprintf("%d %s", e.Revision, e.Image))
	}
	return out
}

func TestRecordStartsWithTheFirstRelease(t *testing.T) {
	annotations, revision := Record(nil, "", Entry{Image: "app:v1", Trigger: TriggerManual})

	assert.Equal(t, 1, revision)
	history := Load(annotations)
	require.Len(t, history, 1)
	assert.Equal(t, "app:v1", history[0].Image)
	assert.NotEmpty(t, history[0].Timestamp)
}

func TestRecordKeepsTheRunningImageWhenItWasNeverRecorded(t *testing.T) {
	annotations, revision := Record(map[string]string{"other": "value"}, "app:v1", Entry{Image: "app:v2", Trigger: "webhook"})

	assert.Equal(t, 2, revision)
	assert.Equal(t, []string{"2 app:v2", "1 app:v1"}, images(annotations))
	assert.Empty(t, Load(annotations)[1].Timestamp, "nothing says when the running image was deployed")
	assert.Equal(t, "value", annotations["other"])
}

func TestRecordDoesNotRepeatARecordedRunningImage(t *testing.T) {
	annotations, _ := Record(nil, "", Entry{Image: "app:v1"})
	annotations, _ = Record(annotations, "app:v1", Entry{Image: "app:v2"})

	assert.Equal(t, []string{"2 app:v2", "1 app:v1"}, images(annotations))
}

func TestRecordAddsOneEntryWhenTheSameImageIsDeployedAgain(t *testing.T) {
	annotations, _ := Record(nil, "app:latest", Entry{Image: "app:latest", Commit: "abc123"})

	assert.Equal(t, []string{"1 app:latest"}, images(annotations))
}

func TestRecordKeepsAnImageThatThePlaceholderReplaces(t *testing.T) {
	annotations, revision := Record(nil, "app:v1", Entry{Image: PlaceholderImage})
	assert.Zero(t, revision)
	annotations, _ = Record(annotations, "app:v1", Entry{Image: PlaceholderImage})
	annotations, _ = Record(annotations, PlaceholderImage, Entry{Image: "app:v2"})

	assert.Equal(t, []string{"2 app:v2", "1 app:v1"}, images(annotations))
}

func TestKeepRunningRecordsAnUnrecordedImageOnce(t *testing.T) {
	annotations := KeepRunning(map[string]string{"other": "kept"}, "app:v1")
	history := Load(annotations)
	require.Len(t, history, 1)
	assert.Equal(t, Entry{Revision: 1, Image: "app:v1", Trigger: TriggerManual}, history[0], "its deploy time is unknown")
	assert.Equal(t, "kept", annotations["other"])

	assert.Equal(t, annotations, KeepRunning(annotations, "app:v1"))
	assert.Empty(t, Load(KeepRunning(nil, PlaceholderImage)))
	assert.Empty(t, Load(KeepRunning(nil, "")))
}

func TestRecordAddsNothingWhenAReleaseIsSentTwice(t *testing.T) {
	release := Entry{Image: "app:v2", Commit: "abc123", Trigger: "webhook"}
	first, _ := Record(nil, "app:v1", release)
	again, revision := Record(first, "app:v2", release)

	assert.Equal(t, first, again)
	assert.Equal(t, 2, revision)

	release.Commit = "def456"
	rebuilt, _ := Record(first, "app:v2", release)
	assert.Equal(t, []string{"3 app:v2", "2 app:v2", "1 app:v1"}, images(rebuilt), "another commit under the same tag is a release")
}

func TestRecordAddsAnImageSetOutsideTheHistory(t *testing.T) {
	annotations, _ := Record(nil, "", Entry{Image: "app:v1"})
	annotations, _ = Record(annotations, "app:v2", Entry{Image: "app:v3"})

	assert.Equal(t, []string{"3 app:v3", "2 app:v2", "1 app:v1"}, images(annotations))
}

func TestRecordSkipsTheBuildPlaceholder(t *testing.T) {
	annotations, revision := Record(nil, "", Entry{Image: PlaceholderImage})
	assert.Zero(t, revision)
	assert.Empty(t, Load(annotations))

	annotations, _ = Record(annotations, PlaceholderImage, Entry{Image: "app:abc", Trigger: "build"})
	assert.Equal(t, []string{"1 app:abc"}, images(annotations))
}

func TestRecordKeepsTheNewestEntries(t *testing.T) {
	var annotations map[string]string
	running := ""
	for i := 1; i <= 15; i++ {
		image := fmt.Sprintf("app:v%d", i)
		annotations, _ = Record(annotations, running, Entry{Image: image})
		running = image
	}

	history := Load(annotations)
	require.Len(t, history, MaxEntries)
	assert.Equal(t, 15, history[0].Revision)
	assert.Equal(t, 6, history[MaxEntries-1].Revision)
}

func TestRecordLeavesItsInputAlone(t *testing.T) {
	in := map[string]string{"other": "value"}
	_, _ = Record(in, "", Entry{Image: "app:v1"})
	assert.Equal(t, map[string]string{"other": "value"}, in)
}

func TestLoadReadsNothingFromMissingOrMalformedHistory(t *testing.T) {
	for _, annotations := range []map[string]string{nil, {"other": "value"}, {Annotation: ""}, {Annotation: "not json"}} {
		assert.Nil(t, Load(annotations))
	}
}

func TestEntriesKeepEveryFieldWhenRewritten(t *testing.T) {
	written := `{"revision":2,"image":"registry.example.com/shop/checkout:def678","commit":"def678","trigger":"build","timestamp":"2026-08-19T04:00:00Z","build":"checkout-build-def678"}`
	annotations, _ := Record(map[string]string{Annotation: "[" + written + "]"}, "registry.example.com/shop/checkout:def678", Entry{Image: "app:v3"})

	kept, err := json.Marshal(Load(annotations)[1])
	require.NoError(t, err)
	assert.JSONEq(t, written, string(kept))
}
