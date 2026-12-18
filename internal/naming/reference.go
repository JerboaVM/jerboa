package naming

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// DefaultRegistry is the registry image references name when they name none.
const DefaultRegistry = "registry.jerboa.dev"

var (
	namespaceRE  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38})$`)
	repositoryRE = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	tagRE        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	digestRE     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// A registry is a host name or an IPv4 address, or an IPv6 address in
	// brackets, with an optional port. Nothing else: "user@host" would be
	// dialed as host while the reference shows the text before the "@".
	registryRE = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*|\[[0-9a-f:.]+\])(?::[0-9]{1,5})?$`)
)

// ImageReference names an image in a registry:
// [registry/]namespace/repository[:tag|@sha256:<hex>].
type ImageReference struct {
	Registry   string
	Namespace  string
	Repository string
	Tag        string
	Digest     string
}

// CanonicalRegistry returns the one spelling of a registry, host[:port]:
// lowercase, without the root's trailing dot on the host, without the HTTPS
// default port, and with the port in plain decimal. The signing rules and the
// remembered signers are looked up by this name, so every spelling that
// reaches the same server ("REGISTRY.JERBOA.DEV", "registry.jerboa.dev.",
// "registry.jerboa.dev.:443") must give "registry.jerboa.dev". A spelling
// that has no single canonical form (a port with leading zeros, out of range,
// or followed by anything; characters outside ASCII) is refused rather than
// guessed at.
func CanonicalRegistry(s string) (string, error) {
	bad := fmt.Errorf("invalid registry %q (want host[:port])", s)
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return "", bad
		}
	}
	s = strings.ToLower(s)
	host, port, hasPort := s, "", false
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", bad
		}
		host = s[:end+1]
		if rest := s[end+1:]; rest != "" {
			if rest[0] != ':' {
				return "", bad
			}
			port, hasPort = rest[1:], true
		}
	} else {
		if strings.Count(s, ":") > 1 {
			return "", bad
		}
		if i := strings.IndexByte(s, ':'); i >= 0 {
			host, port, hasPort = s[:i], s[i+1:], true
		}
		host = strings.TrimSuffix(host, ".")
	}
	if hasPort {
		if port == "" || len(port) > 5 || (len(port) > 1 && port[0] == '0') {
			return "", bad
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", bad
		}
		if n == 443 {
			hasPort = false
		}
	}
	out := host
	if hasPort {
		out += ":" + port
	}
	if len(out) > 253 || !registryRE.MatchString(out) {
		return "", bad
	}
	return out, nil
}

// ParseImageReference parses s. The first component is a registry when it
// contains a dot or a colon or is "localhost", as with Docker; otherwise the
// registry is DefaultRegistry. Without a tag or digest the tag is "latest".
// The registry is returned in its canonical spelling (CanonicalRegistry).
func ParseImageReference(s string) (ImageReference, error) {
	var r ImageReference
	rest := s
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		r.Digest = rest[i+1:]
		rest = rest[:i]
		if !digestRE.MatchString(r.Digest) {
			return r, fmt.Errorf("image reference %q: invalid digest", s)
		}
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 3 || (len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost")) {
		reg, err := CanonicalRegistry(parts[0])
		if err != nil {
			return r, fmt.Errorf("image reference %q: invalid registry (want host[:port])", s)
		}
		r.Registry, parts = reg, parts[1:]
	} else {
		r.Registry = DefaultRegistry
	}
	if len(parts) != 2 {
		return r, fmt.Errorf("image reference %q: want [registry/]namespace/repository[:tag]", s)
	}
	r.Namespace, r.Repository = parts[0], parts[1]
	if i := strings.LastIndex(r.Repository, ":"); i >= 0 {
		r.Tag, r.Repository = r.Repository[i+1:], r.Repository[:i]
		if !tagRE.MatchString(r.Tag) {
			return r, fmt.Errorf("image reference %q: invalid tag", s)
		}
	}
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	if !namespaceRE.MatchString(r.Namespace) {
		return r, fmt.Errorf("image reference %q: invalid namespace (lowercase GitHub login or organization)", s)
	}
	if len(r.Repository) > 128 || !repositoryRE.MatchString(r.Repository) {
		return r, fmt.Errorf("image reference %q: invalid repository", s)
	}
	return r, nil
}

// Name is the image name in the local store: namespace/repository, prefixed
// by the registry unless it is the default one.
func (r ImageReference) Name() string {
	name := r.Namespace + "/" + r.Repository
	if r.Registry != DefaultRegistry {
		name = r.Registry + "/" + name
	}
	return name
}

// String renders the reference in its shortest form.
func (r ImageReference) String() string {
	s := r.Name()
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// ValidateLocalImageName checks the name and tag an image is stored under
// (jerboa build --name, jerboa tag): what listings print and commands take
// back as one argument, so neither holds whitespace, control characters or
// "@", and the tag is a registry tag. An empty tag is "latest".
func ValidateLocalImageName(name, tag string) error {
	if name == "" {
		return fmt.Errorf("image name must not be empty")
	}
	if len(name) > 255 {
		return fmt.Errorf("image name %.32q... is longer than 255 characters", name)
	}
	for _, r := range name {
		if r <= ' ' || r == 0x7f || r == '@' || r == '"' || r == '\\' {
			return fmt.Errorf("invalid image name %q: no spaces, control characters, quotes, backslashes or @", name)
		}
	}
	if tag != "" && !tagRE.MatchString(tag) {
		return fmt.Errorf("invalid tag %q: letters, digits and _.- , at most 128 characters, not starting with . or -", tag)
	}
	return nil
}

// ValidateNewImageName is ValidateLocalImageName for a name the user gives
// an image now (jerboa build --name, jerboa tag): it must also be lowercase,
// as registries require of a repository, so the image can later be pushed
// under the same name. Images stored before under a name with capitals keep
// working: only a new name is checked.
func ValidateNewImageName(name, tag string) error {
	if err := ValidateLocalImageName(name, tag); err != nil {
		return err
	}
	if lower := strings.ToLower(name); lower != name {
		return fmt.Errorf("invalid image name %q: use lowercase letters (%s), as registries require", name, lower)
	}
	return nil
}
