Both supported quotas have an AWS default of five per Region.

| Service code | Quota code | Limit |
|---|---|---|
| `ec2` | `L-0263D0A3` | EC2-VPC Elastic IPs |
| `vpc` | `L-F678F1CE` | VPCs per Region |

Applied quotas reflect the gateway's configured limits and any overrides for the
calling account. When enforcement is disabled or the account is exempt, the API
reports AWS defaults. A zero limit prevents allocations. An explicitly unlimited
quota has no numeric applied value, so the applied list omits it and
`GetServiceQuota` returns `NoSuchResourceException`.

The API is read-only. The VPC metric describes the AWS quota and does not
publish data to CloudWatch.
