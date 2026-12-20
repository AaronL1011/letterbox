package ui

import "github.com/aaronl1011/letterbox/internal/platform/id"

// ProtoID stands in for the item ID in a synced collection's prototype row. The
// client swaps it for the real ID wherever it appears (ids, hrefs, form values).
var ProtoID = id.MustParse("00000000-0000-7000-8000-000000000000")
