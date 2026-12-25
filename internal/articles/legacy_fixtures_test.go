package articles

import _ "embed"

// Released SQL schemas are retained verbatim only for upgrade regression tests.

//go:embed testdata/legacy/schema.sql
var schema string

//go:embed testdata/legacy/push_identity.sql
var pushIdentitySchema string

//go:embed testdata/legacy/initial_discovery.sql
var initialDiscoverySchema string

//go:embed testdata/legacy/events.sql
var eventsSchema string

//go:embed testdata/legacy/publisher_identity.sql
var publisherIdentitySchema string

//go:embed testdata/legacy/article_media.sql
var articleMediaSchema string
