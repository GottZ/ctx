package packfmt

import "encoding/json"

// jsonMarshal keeps the test fixture honest about the on-disk encoding.
func jsonMarshal(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }
