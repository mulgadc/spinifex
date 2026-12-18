import {
  type Action,
  type CreateLoadBalancerCommandInput,
  type CreateTargetGroupCommandInput,
  type RuleCondition,
  type TargetDescription,
  CreateListenerCommand,
  CreateLoadBalancerCommand,
  CreateRuleCommand,
  CreateTargetGroupCommand,
  DeleteListenerCommand,
  DeleteLoadBalancerCommand,
  DeleteRuleCommand,
  DeleteTargetGroupCommand,
  DeregisterTargetsCommand,
  ModifyListenerCommand,
  ModifyLoadBalancerAttributesCommand,
  ModifyRuleCommand,
  ModifyTargetGroupAttributesCommand,
  RegisterTargetsCommand,
  SetSecurityGroupsCommand,
  SetSubnetsCommand,
} from "@aws-sdk/client-elastic-load-balancing-v2"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { getElbv2Client } from "@/lib/aws-client"
import {
  type CreateLoadBalancerFormData,
  type CreateTargetGroupFormData,
  type ListenerProtocolValue,
  isHttpHealthCheck,
  isSecureProtocol,
} from "@/types/elbv2"
import { toSdkTags } from "@/types/tags"

export function useDeleteLoadBalancer() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (loadBalancerArn: string) => {
      const command = new DeleteLoadBalancerCommand({
        LoadBalancerArn: loadBalancerArn,
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "loadBalancers"],
      })
    },
  })
}

export interface ModifyLoadBalancerAttributesParams {
  loadBalancerArn: string
  attributes: { key: string; value: string }[]
}

export function useModifyLoadBalancerAttributes() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: ModifyLoadBalancerAttributesParams) => {
      const command = new ModifyLoadBalancerAttributesCommand({
        LoadBalancerArn: params.loadBalancerArn,
        Attributes: params.attributes.map((a) => ({
          Key: a.key,
          Value: a.value,
        })),
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: [
          "elbv2",
          "loadBalancers",
          variables.loadBalancerArn,
          "attributes",
        ],
      })
    },
  })
}

export interface SetSecurityGroupsParams {
  loadBalancerArn: string
  securityGroupIds: string[]
}

// useSetSecurityGroups replaces the security groups associated with a load
// balancer (SetSecurityGroups). The new set takes effect on the live data plane
// server-side; the LB query is invalidated so the detail page reflects it.
export function useSetSecurityGroups() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: SetSecurityGroupsParams) => {
      const command = new SetSecurityGroupsCommand({
        LoadBalancerArn: params.loadBalancerArn,
        SecurityGroups: params.securityGroupIds,
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "loadBalancers", variables.loadBalancerArn],
      })
    },
  })
}

export interface SetSubnetsParams {
  loadBalancerArn: string
  subnetIds: string[]
}

// useSetSubnets replaces the subnets a load balancer fronts (SetSubnets).
// Server-side this re-homes the LB by relaunching its system VM, so the LB
// query is invalidated to reflect the new availability zones once it settles.
export function useSetSubnets() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: SetSubnetsParams) => {
      const command = new SetSubnetsCommand({
        LoadBalancerArn: params.loadBalancerArn,
        Subnets: params.subnetIds,
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "loadBalancers", variables.loadBalancerArn],
      })
    },
  })
}

// Path and Matcher apply only to an HTTP or HTTPS health check; a TCP health
// check rejects them.
function targetGroupInput(
  tg: CreateTargetGroupFormData,
): CreateTargetGroupCommandInput {
  const httpHealthCheck = isHttpHealthCheck(tg.healthCheck.protocol)

  return {
    Name: tg.name,
    Protocol: tg.protocol,
    Port: tg.port,
    VpcId: tg.vpcId,
    TargetType: "instance",
    HealthCheckProtocol: tg.healthCheck.protocol,
    HealthCheckPath: httpHealthCheck ? tg.healthCheck.path : undefined,
    HealthCheckPort: tg.healthCheck.port,
    HealthCheckIntervalSeconds: tg.healthCheck.intervalSeconds,
    HealthCheckTimeoutSeconds: tg.healthCheck.timeoutSeconds,
    HealthyThresholdCount: tg.healthCheck.healthyThresholdCount,
    UnhealthyThresholdCount: tg.healthCheck.unhealthyThresholdCount,
    Matcher: httpHealthCheck ? { HttpCode: tg.healthCheck.matcher } : undefined,
    Tags: toSdkTags(tg.tags),
  }
}

export function useCreateTargetGroup() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateTargetGroupFormData) => {
      const command = new CreateTargetGroupCommand(targetGroupInput(params))

      return await getElbv2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "targetGroups"],
      })
    },
  })
}

export function useDeleteTargetGroup() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (targetGroupArn: string) => {
      const command = new DeleteTargetGroupCommand({
        TargetGroupArn: targetGroupArn,
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "targetGroups"],
      })
    },
  })
}

export interface ModifyTargetGroupAttributesParams {
  targetGroupArn: string
  attributes: { key: string; value: string }[]
}

export function useModifyTargetGroupAttributes() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: ModifyTargetGroupAttributesParams) => {
      const command = new ModifyTargetGroupAttributesCommand({
        TargetGroupArn: params.targetGroupArn,
        Attributes: params.attributes.map((a) => ({
          Key: a.key,
          Value: a.value,
        })),
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: [
          "elbv2",
          "targetGroups",
          variables.targetGroupArn,
          "attributes",
        ],
      })
    },
  })
}

// tlsListenerFields returns the Certificates + SslPolicy command fields for a
// secure listener (HTTPS or NLB TLS), or empty undefined fields otherwise. The
// server rejects certs on a non-secure protocol, so they are only emitted for
// secure ones; SslPolicy is HTTPS-only (NLB TLS policies are not modelled).
interface TlsListenerFields {
  Certificates?: { CertificateArn: string }[]
  SslPolicy?: string
}

function tlsListenerFields(
  protocol: ListenerProtocolValue | undefined,
  certificateArn?: string,
  sslPolicy?: string,
): TlsListenerFields {
  if (!protocol || !isSecureProtocol(protocol) || !certificateArn) {
    return {}
  }

  return {
    Certificates: [{ CertificateArn: certificateArn }],
    SslPolicy: protocol === "HTTPS" ? sslPolicy : undefined,
  }
}

// A gateway listener has no protocol and no port, and AWS refuses either one.
function protocolPortFields(
  protocol: ListenerProtocolValue | undefined,
  port: number | undefined,
): { Protocol?: ListenerProtocolValue; Port?: number } {
  return protocol === undefined ? {} : { Protocol: protocol, Port: port }
}

export interface CreateListenerParams {
  loadBalancerArn: string
  // Unset for a gateway listener.
  protocol?: ListenerProtocolValue
  port?: number
  defaultTargetGroupArn: string
  certificateArn?: string
  sslPolicy?: string
}

export function useCreateListener() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateListenerParams) => {
      const defaultActions: Action[] = [
        {
          Type: "forward",
          TargetGroupArn: params.defaultTargetGroupArn,
        },
      ]

      const command = new CreateListenerCommand({
        LoadBalancerArn: params.loadBalancerArn,
        ...protocolPortFields(params.protocol, params.port),
        DefaultActions: defaultActions,
        ...tlsListenerFields(
          params.protocol,
          params.certificateArn,
          params.sslPolicy,
        ),
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "listeners", variables.loadBalancerArn],
      })
    },
  })
}

export function useDeleteListener() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (listenerArn: string) => {
      const command = new DeleteListenerCommand({ ListenerArn: listenerArn })

      return await getElbv2Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["elbv2", "listeners"] })
    },
  })
}

export interface ModifyListenerParams {
  listenerArn: string
  loadBalancerArn: string
  // Unset for a gateway listener.
  protocol?: ListenerProtocolValue
  port?: number
  defaultTargetGroupArn: string
  certificateArn?: string
  sslPolicy?: string
}

export function useModifyListener() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: ModifyListenerParams) => {
      const defaultActions: Action[] = [
        {
          Type: "forward",
          TargetGroupArn: params.defaultTargetGroupArn,
        },
      ]

      const command = new ModifyListenerCommand({
        ListenerArn: params.listenerArn,
        ...protocolPortFields(params.protocol, params.port),
        DefaultActions: defaultActions,
        ...tlsListenerFields(
          params.protocol,
          params.certificateArn,
          params.sslPolicy,
        ),
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "listeners", variables.loadBalancerArn],
      })
    },
  })
}

export interface LbWizardCreatedResource {
  type: string
  id: string | undefined
}

export interface LbWizardResult {
  loadBalancerArn: string | undefined
  created: LbWizardCreatedResource[]
  error?: Error
  failedStep?: string
}

export interface CreateLoadBalancerWizardParams {
  lb: Omit<CreateLoadBalancerFormData, "listener">
  listener: {
    protocol: ListenerProtocolValue
    port: number
    targetGroupMode: "new" | "existing"
    existingTargetGroupArn?: string
    certificateArn?: string
    sslPolicy?: string
    newTargetGroup?: CreateTargetGroupFormData
  }
}

// AWS refuses a scheme or security groups on a Gateway Load Balancer.
function loadBalancerInput(
  lb: CreateLoadBalancerWizardParams["lb"],
): CreateLoadBalancerCommandInput {
  const gateway = lb.type === "gateway"
  const securityGroups =
    !gateway && lb.securityGroupIds.length > 0 ? lb.securityGroupIds : undefined

  const input: CreateLoadBalancerCommandInput = {
    Name: lb.name,
    Type: lb.type,
    IpAddressType: "ipv4",
    Subnets: lb.subnetIds,
    SecurityGroups: securityGroups,
    Tags: toSdkTags(lb.tags),
  }

  if (!gateway) {
    input.Scheme = lb.scheme
  }

  return input
}

export function useCreateLoadBalancerWizard() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (
      params: CreateLoadBalancerWizardParams,
    ): Promise<LbWizardResult> => {
      const client = getElbv2Client()
      const created: LbWizardCreatedResource[] = []
      let currentStep = ""

      try {
        // Step 1: create new TG if requested
        let targetGroupArn = params.listener.existingTargetGroupArn

        if (params.listener.targetGroupMode === "new") {
          const tg = params.listener.newTargetGroup

          if (!tg) {
            throw new Error(
              "internal error: new target group requested but no data supplied",
            )
          }

          currentStep = "creating target group"

          const tgResult = await client.send(
            new CreateTargetGroupCommand(targetGroupInput(tg)),
          )

          targetGroupArn = tgResult.TargetGroups?.[0]?.TargetGroupArn

          if (!targetGroupArn) {
            throw new Error(
              "Target group was created but no ARN was returned by the API",
            )
          }

          created.push({ type: "Target Group", id: targetGroupArn })
        }

        if (!targetGroupArn) {
          throw new Error("Target group selection is required")
        }

        // Step 2: create LB
        currentStep = "creating load balancer"

        const lbResult = await client.send(
          new CreateLoadBalancerCommand(loadBalancerInput(params.lb)),
        )

        const loadBalancerArn = lbResult.LoadBalancers?.[0]?.LoadBalancerArn

        if (!loadBalancerArn) {
          throw new Error(
            "Load balancer was created but no ARN was returned by the API",
          )
        }

        created.push({ type: "Load Balancer", id: loadBalancerArn })

        // Step 3: create listener
        currentStep = "creating listener"
        const listenerProtocol =
          params.lb.type === "gateway" ? undefined : params.listener.protocol

        await client.send(
          new CreateListenerCommand({
            LoadBalancerArn: loadBalancerArn,
            ...protocolPortFields(listenerProtocol, params.listener.port),
            DefaultActions: [
              { Type: "forward", TargetGroupArn: targetGroupArn },
            ],
            ...tlsListenerFields(
              listenerProtocol,
              params.listener.certificateArn,
              params.listener.sslPolicy,
            ),
          }),
        )
        created.push({ type: "Listener", id: undefined })

        return { loadBalancerArn, created }
      } catch (error) {
        return {
          loadBalancerArn: undefined,
          created,
          error: error instanceof Error ? error : new Error(String(error)),
          failedStep: currentStep,
        }
      }
    },
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: ["elbv2"] })
    },
  })
}

export interface TargetInput {
  id: string
  port?: number
}

export interface RegisterTargetsParams {
  targetGroupArn: string
  targets: TargetInput[]
}

function toTargetDescriptions(targets: TargetInput[]): TargetDescription[] {
  return targets.map((t) => ({
    Id: t.id,
    Port: t.port,
  }))
}

export function useRegisterTargets() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: RegisterTargetsParams) => {
      const command = new RegisterTargetsCommand({
        TargetGroupArn: params.targetGroupArn,
        Targets: toTargetDescriptions(params.targets),
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "targetGroups", variables.targetGroupArn, "health"],
      })
    },
  })
}

export function useDeregisterTargets() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: RegisterTargetsParams) => {
      const command = new DeregisterTargetsCommand({
        TargetGroupArn: params.targetGroupArn,
        Targets: toTargetDescriptions(params.targets),
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "targetGroups", variables.targetGroupArn, "health"],
      })
    },
  })
}

export interface RuleCondInput {
  field: string
  values: string[]
  httpHeaderName?: string
  queryStringPairs?: { key?: string; value: string }[]
}

export interface CreateRuleParams {
  listenerArn: string
  priority: number
  conditions: RuleCondInput[]
  forwardTargetGroupArn: string
}

export function toSDKConditions(conds: RuleCondInput[]): RuleCondition[] {
  return conds.map((c): RuleCondition => {
    switch (c.field) {
      case "host-header": {
        return {
          Field: c.field,
          HostHeaderConfig: { Values: c.values },
        }
      }

      case "path-pattern": {
        return {
          Field: c.field,
          PathPatternConfig: { Values: c.values },
        }
      }

      case "http-header": {
        return {
          Field: c.field,
          HttpHeaderConfig: {
            HttpHeaderName: c.httpHeaderName ?? "",
            Values: c.values,
          },
        }
      }

      case "http-request-method": {
        return {
          Field: c.field,
          HttpRequestMethodConfig: { Values: c.values },
        }
      }

      case "source-ip": {
        return {
          Field: c.field,
          SourceIpConfig: { Values: c.values },
        }
      }

      case "query-string": {
        return {
          Field: c.field,
          QueryStringConfig: {
            Values: (c.queryStringPairs ?? []).map((p) => ({
              Key: p.key && p.key.length > 0 ? p.key : undefined,
              Value: p.value,
            })),
          },
        }
      }

      default: {
        return { Field: c.field, Values: c.values }
      }
    }
  })
}

export function useCreateRule() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: CreateRuleParams) => {
      const actions: Action[] = [
        { Type: "forward", TargetGroupArn: params.forwardTargetGroupArn },
      ]

      const command = new CreateRuleCommand({
        ListenerArn: params.listenerArn,
        Priority: params.priority,
        Conditions: toSDKConditions(params.conditions),
        Actions: actions,
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "listeners", variables.listenerArn, "rules"],
      })
    },
  })
}

export interface ModifyRuleParams {
  ruleArn: string
  listenerArn: string
  conditions?: RuleCondInput[]
  forwardTargetGroupArn?: string
}

export function useModifyRule() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: ModifyRuleParams) => {
      const command = new ModifyRuleCommand({
        RuleArn: params.ruleArn,
        Conditions: params.conditions
          ? toSDKConditions(params.conditions)
          : undefined,
        Actions: params.forwardTargetGroupArn
          ? [
              {
                Type: "forward",
                TargetGroupArn: params.forwardTargetGroupArn,
              },
            ]
          : undefined,
      })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "listeners", variables.listenerArn, "rules"],
      })
    },
  })
}

export interface DeleteRuleParams {
  ruleArn: string
  listenerArn: string
}

export function useDeleteRule() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (params: DeleteRuleParams) => {
      const command = new DeleteRuleCommand({ RuleArn: params.ruleArn })

      return await getElbv2Client().send(command)
    },
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["elbv2", "listeners", variables.listenerArn, "rules"],
      })
    },
  })
}
