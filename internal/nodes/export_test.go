package nodes

// What the tests of the rules reach, which need no database.
var (
	WithDetected = withDetected
	ValidRequest = validRequest
	ValidService = validService
)

// Reserved is what the containers of a node may still take.
func Reserved(all loads, node string) int64 { return all.reserved(node, "") }
