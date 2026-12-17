// Package nbdb contains the libovsdb model of the OVN Northbound database.
// The model comes from the oldest OVN schema that Spinifex supports, so that
// the client connects to that server and to all newer servers.
package nbdb

//go:generate go run github.com/ovn-kubernetes/libovsdb/cmd/modelgen -p nbdb -o . ../testdata/ovn-nb-24.03.6.ovsschema
