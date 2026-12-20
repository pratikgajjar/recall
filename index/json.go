package index

import "encoding/json"

// jsonUnmarshal is the standard library's: this package is linked into a
// daemon (Sova) that keeps to encoding/json.
func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
