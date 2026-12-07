import type {
  BundleObject,
  Connection,
  ConnectionTemplate,
  CopyTask,
  CreateConnectionInput,
  CreateCopyTaskInput,
  DescribeAssessmentsInput,
  DescribeAssessmentsOutput,
  DescribeConnectionsInput,
  DescribeConnectionsOutput,
  DescribeCopyTasksInput,
  DescribeCopyTasksOutput,
  DescribeMigrationsInput,
  DescribeMigrationsOutput,
  GenerateBundleInput,
  GetAssessmentResultsInput,
  GetAssessmentResultsOutput,
  StartAssessmentInput,
  RetryMigrationInput,
  StartMigrationInput,
  WorkloadCheck,
} from "./types"

// One method per spinifex-migration action that a console screen calls, with
// the action's own name.
export interface ConnectionActions {
  CreateConnection: (
    input: CreateConnectionInput,
  ) => Promise<ConnectionTemplate>
  GetConnectionTemplate: (input: {
    ConnectionId: string
    Region?: string
  }) => Promise<ConnectionTemplate>
  VerifyConnection: (input: {
    ConnectionId: string
    ConnectionCode: string
  }) => Promise<{ Connection: Connection }>
  DescribeConnections: (
    input: DescribeConnectionsInput,
  ) => Promise<DescribeConnectionsOutput>
  DeleteConnection: (input: {
    ConnectionId: string
  }) => Promise<{ Connection: Connection }>
}

export interface AssessmentActions {
  StartAssessment: (
    input: StartAssessmentInput,
  ) => Promise<{ AssessmentId: string }>
  DescribeAssessments: (
    input: DescribeAssessmentsInput,
  ) => Promise<DescribeAssessmentsOutput>
  GetAssessmentResults: (
    input: GetAssessmentResultsInput,
  ) => Promise<GetAssessmentResultsOutput>
  GenerateBundle: (input: GenerateBundleInput) => Promise<{ BundleId: string }>
}

export interface CopyTaskActions {
  CreateCopyTask: (
    input: CreateCopyTaskInput,
  ) => Promise<{ CopyTaskId: string }>
  DescribeCopyTasks: (
    input: DescribeCopyTasksInput,
  ) => Promise<DescribeCopyTasksOutput>
  CancelCopyTask: (input: { CopyTaskId: string }) => Promise<{
    CopyTask: CopyTask
  }>
}

// Proposal: the one-button run of copy then apply.
export interface MigrationRunActions {
  StartMigration: (
    input: StartMigrationInput,
  ) => Promise<{ MigrationId: string }>
  // Runs the plan and the apply of a failed run again, with its copied data.
  RetryMigration: (
    input: RetryMigrationInput,
  ) => Promise<{ MigrationId: string }>
  DescribeMigrations: (
    input: DescribeMigrationsInput,
  ) => Promise<DescribeMigrationsOutput>
}

// Not migration actions: a bundle object is an S3 GetObject on the customer's
// bucket, and the checks compose existing EC2, ELBv2 and S3 reads.
export interface WorkloadReads {
  GetBundleObject: (input: { S3Uri: string }) => Promise<BundleObject>
  VerifyWorkload: (input: {
    AssessmentId: string
  }) => Promise<{ Checks: WorkloadCheck[] }>
}

export type MigrationClient = ConnectionActions &
  AssessmentActions &
  CopyTaskActions &
  MigrationRunActions &
  WorkloadReads

// A group moves to the backend whole, so a record and the reads that follow
// it always reach the same store.
export interface RealGroups {
  connection?: ConnectionActions
  assessment?: AssessmentActions
  copyTask?: CopyTaskActions
  migration?: MigrationRunActions
  workload?: WorkloadReads
}

export function createMigrationClient(
  mock: MigrationClient,
  real: RealGroups,
): MigrationClient {
  return {
    ...mock,
    ...real.connection,
    ...real.assessment,
    ...real.copyTask,
    ...real.migration,
    ...real.workload,
  }
}
