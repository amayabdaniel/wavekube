package controller

import (
	"fmt"
	"strings"
)

// PolicyViolationError marks a RANSecurityPolicy breach, as distinct from a
// failure to EVALUATE the policy (the policy object missing, an apiserver
// error). The two need opposite handling: a violation is the operator's spec
// being refused and must not be retried until they change it, while a failed
// evaluation is transient and must be. Returning one `error` for both is how
// the caller ended up doing neither.
type PolicyViolationError struct {
	Rule    string
	Message string
}

func (e *PolicyViolationError) Error() string {
	return fmt.Sprintf("security policy violation (%s): %s", e.Rule, e.Message)
}

// imageFromAllowedRegistry reports whether `image` comes from one of
// `registries`.
//
// The match is anchored at a path boundary, which a plain prefix test is not.
// Both controllers used to compare raw prefixes — one via
// `image[:len(reg)] == reg`, the other via `strings.HasPrefix` — and a prefix
// does not respect the structure of an image reference:
//
//	allowed "nvcr.io"         matched "nvcr.io.attacker.example/aerial:latest"
//	allowed "nvcr.io/nvidia"  matched "nvcr.io/nvidia-evil/payload:latest"
//
// Both of those are registries the operator never allowed, and the second is
// a name an attacker can simply register. A trailing slash in the policy
// value happened to close the second case, so a policy written
// "nvcr.io/nvidia/" was safe and one written "nvcr.io/nvidia" was not —
// a silent, undocumented difference between two spellings of the same
// intention.
//
// The rule here: the image must be the allowed value followed by `/` and at
// least one more character. A bare registry with nothing after it is not an
// image reference, so it is not allowed either.
func imageFromAllowedRegistry(image string, registries []string) bool {
	image = strings.TrimSpace(image)
	if image == "" {
		return false
	}
	for _, reg := range registries {
		reg = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(reg), "/"))
		if reg == "" {
			continue
		}
		rest, ok := strings.CutPrefix(image, reg+"/")
		if ok && rest != "" {
			return true
		}
	}
	return false
}
