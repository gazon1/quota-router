package main

import (
	"strings"
	"testing"
)

// The injector holds the credentials of the deployment and it asks the
// controller for a decision on its own, so it answers on the loopback of the
// host and on nothing else. An address of an external interface is refused
// before the listener is opened.
func TestValidateLoopbackListenAddress(t *testing.T) {
	tests := []struct {
		name    string
		address string
		wantErr bool
	}{
		{"IPv4 loopback", "127.0.0.1:8082", false},
		{"IPv4 loopback ephemeral", "127.0.0.1:0", false},
		{"IPv6 loopback", "[::1]:8082", false},
		{"all IPv4 interfaces", "0.0.0.0:8082", true},
		{"all IPv6 interfaces", "[::]:8082", true},
		{"LAN address", "192.168.1.10:8082", true},
		{"empty host", ":8082", true},
		{"hostname", "localhost:8082", true},
		{"missing port", "127.0.0.1", true},
		{"empty address", "", true},
		{"not an address", "not an address", true},
		{"short IPv4 notation", "127.1:8082", true},
		{"octal IPv4 notation", "0177.0.0.1:8082", true},
		{"IPv4 mapped IPv6", "[::ffff:127.0.0.1]:8082", false},
		{"port is not a number", "127.0.0.1:http", true},
		{"port is out of range", "127.0.0.1:70000", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateLoopbackListenAddress(test.address)
			if test.wantErr && err == nil {
				t.Fatalf("the address %q was accepted, and it is not the loopback of the host", test.address)
			}
			if !test.wantErr && err != nil {
				t.Fatalf("the address %q was refused: %v", test.address, err)
			}
			if err == nil {
				return
			}
			// The error names the address that was refused and the rule that
			// refused it: an operator has to be able to fix the file without
			// reading the source of the injector.
			if !strings.Contains(err.Error(), test.address) {
				t.Errorf("the error %q does not name the address %q", err, test.address)
			}
			if !strings.Contains(err.Error(), "loopback") {
				t.Errorf("the error %q does not say that the injector answers on the loopback", err)
			}
		})
	}
}

// The check refuses an address and never repairs it: a configuration that is
// refused stays refused, and the injector does not listen at all.
func TestValidateLoopbackListenAddressDoesNotRepairTheAddress(t *testing.T) {
	for _, address := range []string{"0.0.0.0:8082", ":8082", "localhost:8082", "127.0.0.1"} {
		if err := validateLoopbackListenAddress(address); err == nil {
			t.Fatalf("the address %q was accepted", address)
		}
	}
}
