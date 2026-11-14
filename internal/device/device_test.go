package device

import (
	"encoding/json"
	"testing"
)

func TestMgmtAddress(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"C0A87AC9"}, "192.168.122.201"},
		// IPv4 wins over IPv6, whatever the order.
		{[]string{"20010DB8000000010000000000000005", "0A000005"}, "10.0.0.5"},
		{[]string{"20010DB8000000010000000000000005"}, "[2001:db8:0:1::5]"},
		// Link-local cannot be reached without an interface.
		{[]string{"FE800000000000000000000000000001"}, ""},
		{[]string{"192.0.2.7"}, "192.0.2.7"},
		{[]string{"2001:db8::7"}, "[2001:db8::7]"},
		// What the fake devices send.
		{[]string{"127.0.0.1:40123"}, "127.0.0.1:40123"},
	} {
		if got := mgmtAddress(tc.in); got != tc.want {
			t.Errorf("mgmtAddress(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSameConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"identical", `{"sys":{"hostname":"a"}}`, `{"sys":{"hostname":"a"}}`, true},
		{"key order", `{"a":1,"b":2}`, `{"b":2,"a":1}`, true},
		{"a value differs", `{"sys":{"hostname":"a"}}`, `{"sys":{"hostname":"b"}}`, false},
		{"something added", `{"if":[{"name":"e1"}]}`, `{"if":[{"name":"e1"},{"name":"e2"}]}`, false},
		// What Infix has in running and not in startup without
		// anything having been changed.
		{"empty container on one side", `{"hw":{"wifi":{},"c":[{"name":"x"}]}}`, `{"hw":{"c":[{"name":"x"}]}}`, true},
		{"nested empty containers", `{"a":{"b":{"c":{}}},"x":1}`, `{"x":1}`, true},
		// A leaf of type empty is written as [null] and is a setting.
		{"empty leaf", `{"if":{"enabled":[null]}}`, `{"if":{}}`, false},
	} {
		var a, b any
		if json.Unmarshal([]byte(tc.a), &a) != nil || json.Unmarshal([]byte(tc.b), &b) != nil {
			t.Fatalf("%s: bad test data", tc.name)
		}
		if got := sameConfig(a, b); got != tc.want {
			t.Errorf("%s: same %v, want %v", tc.name, got, tc.want)
		}
	}
}
