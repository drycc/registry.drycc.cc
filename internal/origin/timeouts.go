package origin

import "time"

// Timeouts from the design specification, section 5.7.
const (
	// HeaderTimeout bounds waiting for the origin's response headers.
	HeaderTimeout = 15 * time.Second
	// ExpectContinueTimeout bounds waiting for a 100-continue before sending
	// the body anyway.
	ExpectContinueTimeout = time.Second
	// ProbeTimeout bounds one mirror probe.
	ProbeTimeout = 3 * time.Second
	// BodyIdleTimeout bounds one read of an origin response body. A stream
	// that keeps making progress is never cut, and its total size is not a
	// limit.
	BodyIdleTimeout = 5 * time.Minute
)
