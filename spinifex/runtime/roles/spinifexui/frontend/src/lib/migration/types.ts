// Request and response shapes of the spinifex-migration API (JSON 1.1).
// A field marked "proposal" is one the console needs that the backend design
// does not name yet; the slice that ships the action decides it.

export type JobStatus =
  | "pending"
  | "running"
  | "paused"
  | "retained"
  | "succeeded"
  | "failed"
  | "cancelled"

export type ConnectionStatus = "pending" | "active" | "deleted"

export interface Connection {
  ConnectionId: string
  Name: string
  Status: ConnectionStatus
  CreatedAt: number
  CertificateSubject: string
  // The AWS console page where the customer uploads the template.
  CreateStackUrl: string
  // The name the console saves the connection's template under.
  TemplateFileName: string
  // Set only by the test fake of the stack setup.
  SetupStage?: "waiting-for-stack" | "stack-creating" | "verifying"
  // Bound by the first successful verification, from the connection code.
  AwsAccountId?: string
  Region?: string
  TrustAnchorArn?: string
  ProfileArn?: string
  DiscoveryRoleArn?: string
  DataRoleArn?: string
  CallerArn?: string
}

// A connection with the CloudFormation template made for it.
export interface ConnectionTemplate {
  Connection: Connection
  TemplateBody: string
  // The stack parameter values of this connection.
  Parameters: TemplateParameter[]
  StackName: string
  // The AWS quick-create link; set when the request names a Region and the
  // cluster has a hosted template.
  QuickCreateUrl?: string
}

export interface TemplateParameter {
  ParameterKey: string
  ParameterValue: string
}

export interface CreateConnectionInput {
  Name: string
  ClientToken: string
}

export interface VerifyConnectionInput {
  ConnectionId: string
  ConnectionCode: string
}

export interface DescribeConnectionsInput {
  ConnectionIds?: string[]
  NextToken?: string
}

export interface DescribeConnectionsOutput {
  Connections: Connection[]
  NextToken?: string
}

export type ResourceStatus =
  | "supported"
  | "supported-with-differences"
  | "not-supported"

export type Verdict = "ready" | "ready-with-differences" | "blocked"

export interface AssessedResource {
  AwsId: string
  Kind: string
  TerraformType: string
  Name: string | null
  Region: string | null
  AvailabilityZone?: string | null
  Attributes: Record<string, string>
  Status: ResourceStatus
  Differences: string[]
  Evidence: string[]
}

// A typed link of the resource map, such as a subnet "in" a VPC.
export interface ResourceLink {
  From: string
  To: string
  Type: string
  Detail?: string
}

// Proposal: the advisory forecast that the assessment shows as a warning.
export interface CapacityForecast {
  RequiredGiB: number
  FreeGiB: number
  VCpus: number
  MemoryGiB: number
}

export interface Bundle {
  BundleId: string
  Status: JobStatus
  Progress: number
  TargetBucketS3Uri: string
  BundleS3Uri?: string
  DifferencesS3Uri?: string
  Sha256?: string
}

export type AssessmentStage = "discovery" | "check" | "complete"

export interface Assessment {
  AssessmentId: string
  ConnectionId: string
  Regions: string[]
  Status: JobStatus
  Progress: number
  StatusMessage: string
  CreatedAt: number
  // Proposal: which stage of the job runs, and what discovery has found.
  Stage: AssessmentStage
  DiscoveredCounts: Record<string, number>
  // Proposal: how many resources the compatibility check has marked so far.
  ResourcesChecked: number
  Verdict?: Verdict
  VerdictBanner?: string
  ResourceCounts?: Record<ResourceStatus, number>
  Blockers?: { AwsId: string; Setting: string }[]
  CapacityForecast?: CapacityForecast
  Bundles: Bundle[]
}

export interface StartAssessmentInput {
  ConnectionId: string
  Regions: string[]
  // Limits discovery to resources with one tag, as Key=Value.
  Selector?: string
  ClientToken: string
}

export interface DescribeAssessmentsInput {
  AssessmentIds?: string[]
  NextToken?: string
}

export interface DescribeAssessmentsOutput {
  Assessments: Assessment[]
  NextToken?: string
}

export interface GetAssessmentResultsInput {
  AssessmentId: string
  Filter?: ResourceStatus
  MaxResults?: number
  NextToken?: string
}

export interface GetAssessmentResultsOutput {
  Resources: AssessedResource[]
  Links: ResourceLink[]
  NextToken?: string
}

export interface Mappings {
  Regions: Record<string, string>
  AvailabilityZones: Record<string, string>
  InstanceTypes: Record<string, string>
}

export interface GenerateBundleInput {
  AssessmentId: string
  TargetBucketS3Uri: string
  Mappings: Mappings
  ClientToken: string
}

// Proposal: "final" is the sync before the DNS switch; its shape is open.
export type CopyPass = "initial" | "final"

export interface VolumeCopy {
  SourceVolumeId: string
  SourceSnapshotId: string
  Name: string
  InstanceName: string
  TargetAddress: string
  Device: string
  SizeGiB: number
  Root: boolean
  Status: JobStatus
  // Proposal: per-volume counters of the copy.
  BlocksTotal: number
  BlocksChecked: number
  BlocksZero: number
  BlocksMismatched: number
  MiBps: number
  TargetVolumeId?: string
  ImageId?: string
  ImageName?: string
}

export interface BucketCopy {
  SourceBucket: string
  TargetBucket: string
  TargetAddress: string
  Status: JobStatus
  ObjectsTotal: number
  ObjectsCopied: number
  BytesCopied: number
  Conflicts: number
}

export interface CopyTask {
  CopyTaskId: string
  ConnectionId: string
  AssessmentId: string
  ServiceRoleArn: string
  Pass: CopyPass
  Status: JobStatus
  Progress: number
  StatusMessage: string
  CreatedAt: number
  Volumes: VolumeCopy[]
  Buckets: BucketCopy[]
  // DescribeMigrations sends the counts; GetMigrationResults sends the lists.
  VolumeCount?: number
  BucketCount?: number
  ResultsS3Uri?: string
}

export interface CreateCopyTaskInput {
  ConnectionId: string
  AssessmentId: string
  ServiceRoleArn: string
  Volumes: string[]
  Buckets: string[]
  Pass: CopyPass
  ClientToken: string
}

export interface DescribeCopyTasksInput {
  CopyTaskIds?: string[]
  NextToken?: string
}

export interface DescribeCopyTasksOutput {
  CopyTasks: CopyTask[]
  NextToken?: string
}

export interface BundleObject {
  FileName: string
  Body: Blob
}

export interface SampleVolume {
  SourceVolumeId: string
  SourceSnapshotId: string
  Name: string
  InstanceName: string
  TargetAddress: string
  Device: string
  SizeGiB: number
  Root: boolean
  BlocksTotal: number
  BlocksMismatched: number
  BlocksZero: number
  BytesSent: number
  Seconds: number
  MiBps: number
  TargetVolumeId: string
  ImageId?: string
  ImageName?: string
}

export interface SampleFixture {
  Source: {
    AwsAccountId: string
    Region: string
    Selector: string
    ApiCalls: number
    Seconds: number
  }
  Resources: AssessedResource[]
  Links: ResourceLink[]
  Verdict: { Verdict: Verdict; Banner: string }
  Volumes: SampleVolume[]
  Bucket: {
    SourceBucket: string
    TargetBucket: string
    TargetAddress: string
    ObjectsTotal: number
    BytesTotal: number
    Seconds: number
  }
}

// Proposal: one run that copies the data, then applies the generated project
// on this cluster. The backend design has the customer apply it.
export type MigrationPhase = "copy" | "plan" | "apply" | "complete"

export interface PlannedResource {
  Address: string
  Kind: string
  Name: string
  Action: "create" | "import"
  // The state the console shows once the resource exists, such as "running".
  State: string
}

export interface MigrationRun {
  MigrationId: string
  AssessmentId: string
  ConnectionId: string
  Status: JobStatus
  Phase: MigrationPhase
  Progress: number
  StatusMessage: string
  CreatedAt: number
  Copy: CopyTask
  Bundle: Bundle
  Plan?: { Add: number; Import: number; Change: number; Destroy: number }
  // Empty from DescribeMigrations; GetMigrationResults reads the list.
  Applied: PlannedResource[]
  AppliedCount: number
  // The count of applied resources for each kind.
  AppliedKinds: Record<string, number>
  DifferenceCount: number
  // The newest results snapshot. 0 means no snapshot yet.
  ResultsRevision: number
  ResultsPages: number
  Endpoint?: string
}

export interface GetMigrationResultsInput {
  MigrationId: string
  NextToken?: string
}

// One page of a results snapshot of a migration.
export interface MigrationResults {
  MigrationId: string
  ResultsRevision: number
  ResultsPages: number
  Volumes: VolumeCopy[]
  Buckets: BucketCopy[]
  Applied: PlannedResource[]
  Differences: string[]
  Log: string[]
  NextToken?: string
}

export interface StartMigrationInput {
  AssessmentId: string
  ClientToken: string
  ServiceRoleArn?: string
}

export interface RetryMigrationInput {
  MigrationId: string
}

export interface DescribeMigrationsInput {
  MigrationIds?: string[]
  NextToken?: string
}

export interface DescribeMigrationsOutput {
  Migrations: MigrationRun[]
  NextToken?: string
}
