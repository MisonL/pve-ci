// Package schema holds the identifier grammars used before any value is
// spliced into a filesystem path, SSH argument or HMAC purpose.
package schema

import "regexp"

var (
	hex64RE       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	projectSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	runIDRE       = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}-[a-z0-9]{1,64}-[a-z0-9]{4,8}$`)
	clusterIDRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	nodeNameRE    = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
)

// ValidHex64 reports whether s is a lowercase 64-char hex digest.
func ValidHex64(s string) bool { return hex64RE.MatchString(s) }

// ValidProjectSlug reports whether s is a valid project slug.
func ValidProjectSlug(s string) bool { return projectSlugRE.MatchString(s) }

// ValidRunID reports whether s matches the v1 run id format.
func ValidRunID(s string) bool { return runIDRE.MatchString(s) }

// ValidClusterID reports whether s is a valid cluster id.
func ValidClusterID(s string) bool { return clusterIDRE.MatchString(s) }

// ValidNodeName reports whether s is a valid PVE node short name. Node names are
// spliced into pvesh paths (/nodes/<node>/...) and sent to the host wrapper, so they
// get the same grammar guard as storage names (letters, digits, hyphen, <= 63 chars).
func ValidNodeName(s string) bool { return nodeNameRE.MatchString(s) }
