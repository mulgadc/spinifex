import { Activity, Eye, Gauge, HardDrive, Network } from "lucide-react"
import { useState } from "react"

import { DetailPanel, type PanelTabSpec } from "@/components/detail-panel"
import { StateBadge } from "@/components/state-badge"
import type { PanelTab } from "@/lib/panel-search"
import type { NodeInfo } from "@/queries/admin"
import type { NodeFacts } from "@/queries/nodes"

import { NodeDisks } from "./node-disks"
import { NodeHardware } from "./node-hardware"
import { NodeMetrics } from "./node-metrics"
import { NodeNetwork } from "./node-network"
import { NodeNetworkTest } from "./node-network-test"

interface NodeDetailsProps {
  node: NodeInfo
  facts: NodeFacts | undefined
  peers: readonly string[]
  tab: PanelTab
  onTabChange: (tab: PanelTab) => void
  onClose: () => void
}

// One cluster node: what it is, how it is wired, how busy it is, and how fast
// it can talk to its peers.
export function NodeDetails({
  node,
  facts,
  peers,
  tab,
  onTabChange,
  onClose,
}: NodeDetailsProps) {
  // The test a hosted sign-in started, kept while the panel switches tabs.
  const [startedTest, setStartedTest] = useState<string | null>(null)

  const model = facts
    ? [facts.system.vendor, facts.system.product].filter(Boolean).join(" ")
    : ""

  const tabs: PanelTabSpec[] = [
    {
      id: "overview",
      label: "Hardware",
      icon: Eye,
      content: <NodeHardware facts={facts} />,
    },
    {
      id: "network",
      label: "Network",
      icon: Network,
      content: <NodeNetwork facts={facts} />,
    },
    {
      id: "disks",
      label: "Disks",
      icon: HardDrive,
      content: <NodeDisks facts={facts} />,
    },
    {
      id: "monitoring",
      label: "Metrics",
      icon: Activity,
      content: <NodeMetrics node={node.node} />,
    },
    {
      id: "speedtest",
      label: "Network test",
      icon: Gauge,
      content: (
        <NodeNetworkTest
          facts={facts}
          node={node.node}
          onStarted={setStartedTest}
          peers={peers}
          startedId={startedTest}
        />
      ),
    },
  ]

  return (
    <DetailPanel
      closeLabel="Close node details"
      label="Node details"
      onClose={onClose}
      onTabChange={onTabChange}
      subtitle={model || node.host}
      summary={<StateBadge state={node.status} />}
      tab={tab}
      tabs={tabs}
      title={node.node}
    />
  )
}
