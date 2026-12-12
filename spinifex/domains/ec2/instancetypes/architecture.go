package instancetypes

import (
	"runtime"
	"strings"
)

// armFamilies holds every family an ARM CPU generation offers. Any other family
// in instanceFamilyDefs is x86_64.
var armFamilies = func() map[string]bool {
	m := map[string]bool{}
	for _, gen := range []cpuGeneration{genARMNeoverseN1, genARMNeoverseV1, genARMNeoverseV2, genUnknownARM} {
		for _, f := range gen.families {
			m[f] = true
		}
	}
	return m
}()

// DefaultArchitecture returns "arm64" or "x86_64" for an instance type name; ok
// is false for an unknown type. Like DefaultMemoryMiB it is host-independent,
// so an x86 node can answer for a Graviton type it cannot run.
func DefaultArchitecture(instanceType string) (arch string, ok bool) {
	if isGB10Type(instanceType) {
		return "arm64", true
	}
	if _, known := defaultMemoryMiBByInstanceType[instanceType]; !known {
		return "", false
	}
	family, _, _ := strings.Cut(instanceType, ".")
	if armFamilies[family] {
		return "arm64", true
	}
	return "x86_64", true
}

// HostArchitecture returns this host's architecture in the form instance types
// use: "x86_64" for Go's "amd64", and the Go name ("arm64") otherwise.
func HostArchitecture() string {
	if runtime.GOARCH == "amd64" {
		return "x86_64"
	}
	return runtime.GOARCH
}
