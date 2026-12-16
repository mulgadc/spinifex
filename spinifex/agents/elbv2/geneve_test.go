package elbv2

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gwlbVector is a GWLB packet written out by hand from RFC 8926 and the option
// rules gwlbtun applies: class 0x0108, endpoint ID, attachment ID, cookie.
var gwlbVector = strings.Join([]string{
	"08000800",                         // ver 0, 8 option words, IPv4
	"00000000",                         // VNI 0
	"01080102", "0fedcba987654321",     // endpoint ID
	"01080202", "0000000000000000",     // attachment ID
	"01080301", "a1b2c3d4",             // flow cookie
	"4500001c000000004011000000000000", // inner packet bytes
}, "")

func TestGENEVE_EncodesTheGWLBVector(t *testing.T) {
	want, err := hex.DecodeString(gwlbVector)
	require.NoError(t, err)
	inner := want[geneveGWLBHeaderLen:]
	got := AppendGENEVE(nil, GENEVEHeader{Protocol: etherTypeIPv4, EndpointID: 0x0fedcba987654321, FlowCookie: 0xa1b2c3d4}, inner)
	assert.Equal(t, hex.EncodeToString(want), hex.EncodeToString(got))
	assert.Len(t, got[:geneveGWLBHeaderLen], 40, "with outer IPv4 and UDP the overhead is 68 bytes")
}

func TestGENEVE_DecodesTheGWLBVector(t *testing.T) {
	pkt, err := hex.DecodeString(gwlbVector)
	require.NoError(t, err)
	h, inner, err := ParseGENEVE(pkt)
	require.NoError(t, err)
	assert.Equal(t, GENEVEHeader{Protocol: etherTypeIPv4, EndpointID: 0x0fedcba987654321, FlowCookie: 0xa1b2c3d4}, h)
	assert.Equal(t, pkt[40:], inner)
}

// An appliance may reorder options or add its own; the three must still be there.
func TestGENEVE_DecodesReorderedAndForeignOptions(t *testing.T) {
	pkt, err := hex.DecodeString(strings.Join([]string{
		"0a0086dd", "00000000",
		"01080301", "00000007",
		"01230101", "deadbeef", // another class, ignored
		"01080202", "0000000000000002",
		"01080102", "0000000000000005",
		"60",
	}, ""))
	require.NoError(t, err)
	h, inner, err := ParseGENEVE(pkt)
	require.NoError(t, err)
	assert.Equal(t, GENEVEHeader{Protocol: etherTypeIPv6, EndpointID: 5, AttachmentID: 2, FlowCookie: 7}, h)
	assert.Equal(t, []byte{0x60}, inner)
}

func TestGENEVE_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		hex  string
		want error
	}{
		"short":         {"0800", errGENEVEShort},
		"version":       {"48000800" + "00000000", errGENEVEVersion},
		"optlen":        {"08000800" + "00000000", errGENEVEOptLen},
		"ethernet":      {"00006558" + "00000000", errGENEVEProtocol},
		"no cookie":     {"06000800" + "00000000" + "01080102" + "0000000000000001" + "01080202" + "0000000000000000", errGENEVEOptions},
		"wrong lengths": {"08000800" + "00000000" + "01080101" + "00000001" + "01080202" + "0000000000000000" + "01080302" + "0000000000000001", errGENEVEOptions},
	} {
		pkt, err := hex.DecodeString(tc.hex)
		require.NoError(t, err, name)
		_, _, err = ParseGENEVE(pkt)
		assert.ErrorIs(t, err, tc.want, name)
	}
}
