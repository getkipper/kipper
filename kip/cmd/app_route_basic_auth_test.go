package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWriteBasicAuthUsers(t *testing.T) {
	var out bytes.Buffer
	writeBasicAuthUsers(&out, "docs", true, []string{"ana", "ben"})
	assert.Equal(t, "\n  Basic auth for docs: on, 2 users\n    ana\n    ben\n\n", out.String())

	out.Reset()
	writeBasicAuthUsers(&out, "docs", true, nil)
	assert.Contains(t, out.String(), "on, no users")
	assert.Contains(t, out.String(), "refuses every visitor")

	out.Reset()
	writeBasicAuthUsers(&out, "docs", false, nil)
	assert.Equal(t, "\n  Basic auth for docs: off\n\n", out.String())

	out.Reset()
	writeBasicAuthUsers(&out, "docs", false, []string{"ana"})
	assert.Contains(t, out.String(), "off")
	assert.Contains(t, out.String(), "ana")
	assert.Contains(t, out.String(), "turned on")
}

func TestReadBasicAuthPasswordAsksTwiceOnATerminal(t *testing.T) {
	answers := []string{"pass-one", "pass-one"}
	read := func(string) (string, error) { a := answers[0]; answers = answers[1:]; return a, nil }
	pw, err := readBasicAuthPassword(read, true, "ana")
	assert.NoError(t, err)
	assert.Equal(t, "pass-one", pw)

	answers = []string{"pass-one", "pass-two"}
	_, err = readBasicAuthPassword(read, true, "ana")
	assert.ErrorContains(t, err, "differ")
}

func TestReadBasicAuthPasswordReadsOnceFromAPipe(t *testing.T) {
	calls := 0
	read := func(string) (string, error) { calls++; return "pass-one", nil }
	pw, err := readBasicAuthPassword(read, false, "ana")
	assert.NoError(t, err)
	assert.Equal(t, "pass-one", pw)
	assert.Equal(t, 1, calls)
}

func TestConfirmBasicAuthOff(t *testing.T) {
	assert.NoError(t, confirmBasicAuthOff(strings.NewReader(""), false, true))
	assert.ErrorContains(t, confirmBasicAuthOff(strings.NewReader(""), false, false), "--yes")
	assert.NoError(t, confirmBasicAuthOff(strings.NewReader("y\n"), true, false))
	assert.Error(t, confirmBasicAuthOff(strings.NewReader("n\n"), true, false))
}

func TestWriteBasicAuthUsersShowsAnEscapeSequenceInsteadOfRunningIt(t *testing.T) {
	var out bytes.Buffer
	writeBasicAuthUsers(&out, "docs", true, []string{"ana", "ev\x1b[1A\x1b[2Kil"})
	assert.NotContains(t, out.String(), "\x1b")
	assert.Contains(t, out.String(), `"ev\x1b[1A\x1b[2Kil"`)
}
