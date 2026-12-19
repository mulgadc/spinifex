import type { ServiceConfiguration } from "@aws-sdk/client-ec2"
import type { LoadBalancer } from "@aws-sdk/client-elastic-load-balancing-v2"

// The load balancer's name from its ARN, which ends in
// loadbalancer/<type>/<name>/<id>; any other value is returned unchanged.
export function loadBalancerName(arn: string): string {
  const parts = arn.split(":loadbalancer/")[1]?.split("/")

  return parts?.length === 3 && parts[1] ? parts[1] : arn
}

// The Gateway Load Balancers a service can offer: active ones of type gateway.
// A load balancer that is already in a service stays offered, and EC2 refuses it.
export function offerableGatewayLoadBalancers(
  lbs: readonly LoadBalancer[],
): LoadBalancer[] {
  return lbs.filter(
    (lb) => lb.Type === "gateway" && lb.State?.Code === "active",
  )
}

// The service's type, which EC2 gives as a list of one.
export function serviceType(config: ServiceConfiguration): string | undefined {
  return config.ServiceType?.[0]?.ServiceType
}
