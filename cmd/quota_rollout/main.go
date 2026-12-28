// Command quota_rollout is an offline review aid. It has no database, API,
// configuration or credential access. Its output never grants authorization.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
)

type decision struct {
	Action   string `json:"action"`
	Reason   string `json:"reason"`
	NextSize int    `json:"next_size,omitempty"`
}

var invalid = errors.New("invalid evidence")

// Reject duplicate fields (including escaped equivalents), trailing values,
// nulls and extreme nesting before decoding to typed observations.
func value(dec *json.Decoder, depth int) (any, error) {
	if depth > 8 {
		return nil, invalid
	}
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return nil, invalid
	}
	switch tok {
	case json.Delim('{'):
		obj := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || obj[name] != nil {
				return nil, invalid
			}
			obj[name], err = value(dec, depth+1)
			if err != nil {
				return nil, err
			}
		}
		_, err = dec.Token()
		return obj, err
	case json.Delim('['):
		arr := []any{}
		for dec.More() {
			field, err := value(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, field)
		}
		_, err = dec.Token()
		return arr, err
	}
	return tok, nil
}

func decode(input io.Reader, out any) bool {
	const size = 128 << 10
	raw, err := io.ReadAll(io.LimitReader(input, size+1))
	if err != nil || len(raw) > size {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	parsed, err := value(d, 0)
	if err != nil || json.Unmarshal(raw, out) != nil {
		return false
	}
	// Round-trip the shape so missing zero-valued incident counters, wrong
	// casing, extra keys and empty arrays substituted for null cannot pass.
	canonical, err := json.Marshal(out)
	if err != nil {
		return false
	}
	d = json.NewDecoder(bytes.NewReader(canonical))
	d.UseNumber()
	want, err := value(d, 0)
	return err == nil && reflect.DeepEqual(parsed, want)
}

func run(args []string, in io.Reader, out io.Writer) int {
	enc := json.NewEncoder(out)
	result := decision{Action: "hold", Reason: "invalid_evidence"}
	if len(args) == 1 {
		switch args[0] {
		case "gate":
			var r evidence
			if decode(in, &r) {
				result = r.evaluate()
			}
		case "desktop":
			var d desktop
			if decode(in, &d) {
				result = d.evaluate()
			}
		case "gate-template":
			if enc.Encode(gateTemplate()) == nil {
				return 0
			}
		case "desktop-template":
			if enc.Encode(desktopTemplate()) == nil {
				return 0
			}
		default:
			result.Reason = "usage"
		}
	}
	if enc.Encode(result) != nil {
		return 2
	}
	if result.Action == "review" {
		return 0
	}
	return 1
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: quota_rollout gate|desktop|gate-template|desktop-template")
		os.Exit(2)
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout))
}
