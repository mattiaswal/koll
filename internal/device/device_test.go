package device

import "testing"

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
