package vpc

// Purpose tags every IP allocation with its semantic role so multi-VPC
// clusters can reclaim / audit by (owner, purpose). The constants match the
// JSON values written to KV records.
const (
	PurposeENIPrimary = "eni-primary"
	PurposeENIPublic  = "eni-public" // auto-assigned public IP
	PurposeEIP        = "eip"
	PurposeIGWLRP     = "igw-lrp"
	// PurposeLBVIP is a private load balancer address. Only its owner's exact
	// mapping token may release it, so the legacy operations refuse it.
	PurposeLBVIP = "lb-vip"
	// PurposeNLBHealth is the address a network load balancer owns in a subnet
	// as the source of its native health checks. Only its owner's exact token
	// may release it, so the legacy operations refuse it.
	PurposeNLBHealth = "nlb-health"
	// PurposeNLBProbe is the address of the probe port a network load balancer
	// owns in a subnet. Only its owner's exact token may release it.
	PurposeNLBProbe = "nlb-probe"
	// PurposeNLBPublic is the public address of an internet-facing network load
	// balancer in one subnet. Its entry carries the owner token in AllocationID
	// and names no interface, so only an unscoped release frees it.
	PurposeNLBPublic = "nlb-public"
)

// ownedLBPurpose reports whether only an exact owner token may write or free
// an address of this purpose.
func ownedLBPurpose(purpose string) bool {
	return purpose == PurposeLBVIP || purpose == PurposeNLBHealth || purpose == PurposeNLBProbe
}
