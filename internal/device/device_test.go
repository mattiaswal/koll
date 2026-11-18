package device

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMgmtAddresses(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"C0A87AC9"}, "192.168.122.201"},
		// IPv4 comes before IPv6, whatever the order.
		{[]string{"20010DB8000000010000000000000005", "0A000005"}, "10.0.0.5 [2001:db8:0:1::5]"},
		{[]string{"20010DB8000000010000000000000005"}, "[2001:db8:0:1::5]"},
		// Link-local cannot be reached without an interface.
		{[]string{"FE800000000000000000000000000001"}, ""},
		{[]string{"192.0.2.7"}, "192.0.2.7"},
		{[]string{"2001:db8::7"}, "[2001:db8::7]"},
		// A device with several, all are kept.
		{[]string{"0A000002", "C0A80002"}, "10.0.0.2 192.168.0.2"},
		// What the fake devices send.
		{[]string{"127.0.0.1:40123"}, "127.0.0.1:40123"},
	} {
		if got := strings.Join(mgmtAddresses(tc.in), " "); got != tc.want {
			t.Errorf("mgmtAddresses(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHeard(t *testing.T) {
	var o ipOper
	in := `{"neighbor":[
		{"ip":"192.168.0.2","link-layer-address":"D6:52:FC:AB:39:0E"},
		{"ip":"fe80::1","link-layer-address":"d6:52:fc:ab:39:0e"},
		{"ip":"2001:db8::2","link-layer-address":"d6:52:fc:ab:39:0e"},
		{"ip":"192.168.0.9"}]}`
	if err := json.Unmarshal([]byte(in), &o); err != nil {
		t.Fatal(err)
	}
	got := o.heard()
	want := []Heard{{"192.168.0.2", "d6:52:fc:ab:39:0e"}, {"[2001:db8::2]", "d6:52:fc:ab:39:0e"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("heard = %v, want %v", got, want)
	}
}

func TestSameConfig(t *testing.T) {
	presence := map[string]bool{"ipv6": true, "vlans": true}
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
		// anything having been changed: a plain container.
		{"empty plain container", `{"hw":{"infix-hardware:wifi":{},"c":[{"name":"x"}]}}`, `{"hw":{"c":[{"name":"x"}]}}`, true},
		{"nested empty plain containers", `{"a":{"b":{"c":{}}},"x":1}`, `{"x":1}`, true},
		// Turning IPv6 on with nothing but its defaults is a change.
		{"empty presence container", `{"if":[{"name":"e1","ietf-ip:ipv6":{}}]}`, `{"if":[{"name":"e1"}]}`, false},
		{"presence container inside plain ones", `{"a":{"b":{"vlans":{}}}}`, `{}`, false},
		{"presence container on both sides", `{"a":{"vlans":{}}}`, `{"a":{"vlans":{}}}`, true},
		// A leaf of type empty is written as [null] and is a setting.
		{"empty leaf", `{"if":{"enabled":[null]}}`, `{"if":{}}`, false},
	} {
		var a, b any
		if json.Unmarshal([]byte(tc.a), &a) != nil || json.Unmarshal([]byte(tc.b), &b) != nil {
			t.Fatalf("%s: bad test data", tc.name)
		}
		if got := sameConfig(a, b, presence); got != tc.want {
			t.Errorf("%s: same %v, want %v", tc.name, got, tc.want)
		}
	}
	// Without the models, no empty container counts.
	var a, b any
	json.Unmarshal([]byte(`{"if":[{"name":"e1","ietf-ip:ipv6":{}}]}`), &a)
	json.Unmarshal([]byte(`{"if":[{"name":"e1"}]}`), &b)
	if !sameConfig(a, b, nil) {
		t.Error("without models, an empty container was counted")
	}
}

func TestPresenceNames(t *testing.T) {
	got := presenceNames(`
module example {
  // container hidden { presence "in a comment"; }
  /* container alsohidden { presence "x"; } */
  container plain {
    description "says presence in a string, and has a { brace";
    leaf a { type string; }
    container inner {
      presence "Enables" + " the thing";
      leaf b { type string; }
    }
  }
  augment "/if:interfaces/if:interface" {
    container ipv6 {
      presence
        'Enables IPv6';
      container autoconf { leaf x { type boolean; } }
    }
  }
  grouping g {
    container vlans { if-feature f; presence "VLAN filtering"; }
  }
  list l { key "k"; leaf k { type string; } leaf presence { type string; } }
}`)
	want := "inner ipv6 vlans"
	if s := strings.Join(got, " "); s != want {
		t.Errorf("presence containers %q, want %q", s, want)
	}
}
