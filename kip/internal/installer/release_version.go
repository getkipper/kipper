package installer

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// releaseVersion is a plain vMAJOR.MINOR.PATCH release tag.
type releaseVersion struct{ major, minor, patch int }

func (v releaseVersion) less(o releaseVersion) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	return v.patch < o.patch
}

var releaseVersionPattern = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// parseReleaseVersion reads a tag such as v1.21.4. Pre-releases and other
// suffixes are refused, because they cannot be placed on an upgrade path.
func parseReleaseVersion(s string) (releaseVersion, error) {
	m := releaseVersionPattern.FindStringSubmatch(s)
	if m == nil {
		return releaseVersion{}, fmt.Errorf("%q is not a release version", s)
	}
	var v releaseVersion
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	v.patch, _ = strconv.Atoi(m[3])
	return v, nil
}

// imageTag returns the tag of an image reference, ignoring any digest, or
// empty when the reference has no tag. A registry port is not a tag.
func imageTag(image string) string {
	ref, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[i+1:]
	}
	return ""
}
