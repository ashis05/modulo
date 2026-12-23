package hostname

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// DefaultAppHostTemplate is the default APP_HOST_TEMPLATE: an app is
// served at <app>-app.<zone>, so no app name can shadow a platform subdomain.
// It is the one place the default lives on the agent side; the panel has the
// same default in panel/src/shared/hostname.ts, and both run
// contracts/testdata/apphosts.json.
const DefaultAppHostTemplate = "{app}-app.{zone}"

const (
	appPlaceholder  = "{app}"
	zonePlaceholder = "{zone}"
	maxSlugLen      = 40 // apps.slug is at most 40 characters
	maxLabelLen     = 63
)

var templateLiteralRe = regexp.MustCompile(`^[a-z0-9-]*$`)

// ErrTemplate is returned by ParseAppHostTemplate for an unusable template.
var ErrTemplate = errors.New("invalid APP_HOST_TEMPLATE")

// AppHostTemplate is a validated APP_HOST_TEMPLATE, split into the literal text
// before and after {app} in the single DNS label under the zone.
type AppHostTemplate struct {
	raw          string
	prefix, tail string
}

// ParseAppHostTemplate validates t. The template must contain {app} and {zone}
// exactly once, end in ".{zone}", and have one DNS label before that dot (the
// Cloudflare wildcard and Universal SSL certificate only cover one label under
// the zone). Outside the placeholders only [a-z0-9-] is allowed, the label may
// not start or end with "-" or hold "--", and the longest rendered label (a
// 40-character slug) must fit in 63 characters.
func ParseAppHostTemplate(t string) (AppHostTemplate, error) {
	bad := func(why string) (AppHostTemplate, error) {
		return AppHostTemplate{}, fmt.Errorf("%w: %q %s", ErrTemplate, t, why)
	}
	if strings.Count(t, appPlaceholder) != 1 {
		return bad("must contain {app} exactly once")
	}
	if strings.Count(t, zonePlaceholder) != 1 {
		return bad("must contain {zone} exactly once")
	}
	label, ok := strings.CutSuffix(t, "."+zonePlaceholder)
	if !ok {
		return bad("must end with .{zone}")
	}
	if strings.Contains(label, ".") {
		return bad("must keep the app in a single label under the zone (no dot before .{zone})")
	}
	prefix, tail, _ := strings.Cut(label, appPlaceholder)
	if !templateLiteralRe.MatchString(prefix) || !templateLiteralRe.MatchString(tail) {
		return bad("may only use a-z, 0-9 and - outside the placeholders")
	}
	if strings.HasPrefix(prefix, "-") || strings.HasSuffix(tail, "-") || strings.Contains(label, "--") {
		return bad("the label must not start or end with - or contain --")
	}
	if len(prefix)+len(tail)+maxSlugLen > maxLabelLen {
		return bad("is too long: a 40-character app name would exceed 63 characters in the label")
	}
	return AppHostTemplate{raw: t, prefix: prefix, tail: tail}, nil
}

// String returns the template text.
func (t AppHostTemplate) String() string { return t.raw }

// Host renders the app's address. slug and zone are validated by the caller.
func (t AppHostTemplate) Host(slug, zone string) string {
	return t.prefix + slug + t.tail + "." + zone
}

// Slug is the inverse of Host: the app whose address is host, if any. It only
// answers for a name directly under the zone that fits the template.
func (t AppHostTemplate) Slug(host, zone string) (string, bool) {
	label, ok := strings.CutSuffix(host, "."+zone)
	if !ok || strings.Contains(label, ".") {
		return "", false
	}
	mid, ok := strings.CutPrefix(label, t.prefix)
	if !ok {
		return "", false
	}
	mid, ok = strings.CutSuffix(mid, t.tail)
	if !ok || mid == "" {
		return "", false
	}
	return mid, true
}

// AppHost renders template for slug under zone. An empty or invalid template
// renders the default: the agent refuses to start with a bad template, so this
// only covers a zero Config in tests.
func AppHost(template, slug, zone string) string {
	if template == "" {
		template = DefaultAppHostTemplate
	}
	t, err := ParseAppHostTemplate(template)
	if err != nil {
		t, _ = ParseAppHostTemplate(DefaultAppHostTemplate)
	}
	return t.Host(slug, zone)
}
