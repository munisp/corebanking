package main

// jsonUnmarshal is isolated here so yaml_lite.go does not import encoding/json
// under a conflicting helper name.
import "encoding/json"

func jsonUnmarshal(b []byte, v interface{}) error { return json.Unmarshal(b, v) }
