// Package sbdb contains the libovsdb model of the OVN Southbound tables that
// Spinifex reads. The model comes from the oldest OVN schema that Spinifex
// supports, so that the client connects to that server and to all newer servers.
package sbdb

//go:generate go run gen.go ../testdata/ovn-sb-24.03.6.ovsschema Service_Monitor
