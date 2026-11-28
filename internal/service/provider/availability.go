package provider

import (
	"fmt"

	"providerbridge/internal/config"
)

// UnavailableOfferError reports an explicitly addressed offer that exists but
// cannot serve new requests. Callers must surface this as a client error for
// that model ID — never silently redirect it to a default provider.
type UnavailableOfferError struct {
	Requested string
	Provider  string
	Model     string
	Reason    config.OfferAvailability
}

func (e *UnavailableOfferError) Error() string {
	switch e.Reason {
	case config.OfferDisabled:
		return fmt.Sprintf("model %q is disabled: offer %s/%s is administratively disabled", e.Requested, e.Provider, e.Model)
	case config.OfferNotAllowed:
		return fmt.Sprintf("model %q is not enabled: offer %s/%s is not on the provider's allowlist", e.Requested, e.Provider, e.Model)
	default:
		return fmt.Sprintf("model %q is unknown: provider %q does not offer %q", e.Requested, e.Provider, e.Model)
	}
}

// NoAvailableMemberError reports an ordered wrapper whose current members can
// all be skipped. The wrapper still exists; nothing can serve it right now.
type NoAvailableMemberError struct {
	Wrapper string
	Skipped []SkippedMember
}

func (e *NoAvailableMemberError) Error() string {
	if len(e.Skipped) == 0 {
		return fmt.Sprintf("route %q has no available member", e.Wrapper)
	}
	details := ""
	for i, member := range e.Skipped {
		if i > 0 {
			details += ", "
		}
		details += fmt.Sprintf("%s/%s (%s)", member.Provider, member.Model, member.Reason)
	}
	return fmt.Sprintf("route %q has no available member: %s", e.Wrapper, details)
}
