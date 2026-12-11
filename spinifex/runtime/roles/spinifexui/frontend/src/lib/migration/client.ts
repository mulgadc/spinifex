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
  GetMigrationResultsInput,
  MigrationResults,
  GenerateBundleInput,
  GetAssessmentResultsInput,
  GetAssessmentResultsOutput,
  StartAssessmentInput,
  RetryMigrationInput,
  StartMigrationInput,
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

// The cutover is not available yet; only the test fake implements this.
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
  // Reads one page of the newest results snapshot, or the page NextToken names.
  GetMigrationResults: (
    input: GetMigrationResultsInput,
  ) => Promise<MigrationResults>
}

// Not a migration action: a bundle object is an S3 GetObject on the
// customer's bucket.
export interface WorkloadReads {
  GetBundleObject: (input: { S3Uri: string }) => Promise<BundleObject>
}

export type MigrationClient = ConnectionActions &
  AssessmentActions &
  MigrationRunActions &
  WorkloadReads
