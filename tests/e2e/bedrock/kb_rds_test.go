//go:build e2e

package bedrock

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockagent"
	"github.com/aws/aws-sdk-go/service/bedrockagentruntime"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestKnowledgeBaseOnCustomerRDS drives a knowledge base whose vectors live in a
// customer RDS PostgreSQL instance, end to end through the public APIs.
//
// Cluster needs (it skips unless OCHRE_E2E_SELFHOST=1, like the other tests here
// that call a served model):
//   - a GPU node that serves the embedding model nomic-embed-text-v1.5 (768
//     dimensions) and the text model meta.llama3-2-1b-instruct-v1:0, both with
//     weights staged in the bedrock-weights bucket, as for TestConverseSelfHost;
//   - the test account granted both models (the platform admin account is
//     granted the whole catalog on first start);
//   - room for one db.t3.micro RDS instance and one nano client VM with apt
//     egress, as for the RDS suite;
//   - the RDS postgres image built from the current tree, so the guest agent
//     serves the knowledge base operations.
//
// The reranker is not needed: retrieval falls back to plain nearest-neighbour
// search when no rerank model is configured.
func TestKnowledgeBaseOnCustomerRDS(t *testing.T) {
	if os.Getenv("OCHRE_E2E_SELFHOST") != "1" {
		t.Skip("OCHRE_E2E_SELFHOST!=1; the knowledge base needs a GPU-served embedding and text model")
	}
	f := requireBedrockFixture(t)
	h := requireKBHarness(t, f)

	const (
		embeddingModel = "nomic-embed-text-v1.5"
		dimensions     = 768
		dbName         = "orders"
		dbMaster       = "appuser"
		dbPassword     = "e2eSup3rSecret1"
		docKey         = "quokka.txt"
		question       = "What is the launch code of the Quokka project?"
	)
	suffix := time.Now().Unix()
	region := os.Getenv("SPINIFEX_AWS_REGION")
	if region == "" {
		region = "ap-southeast-2"
	}
	dbID := fmt.Sprintf("kb-e2e-%d", suffix)
	roleName := fmt.Sprintf("kb-e2e-role-%d", suffix)
	bucket := fmt.Sprintf("kb-e2e-src-%d", suffix)
	// The fact exists only in this document, so a model answering from its own
	// training cannot produce it.
	code := fmt.Sprintf("QK-%d-%d", suffix, suffix%97)
	doc := fmt.Sprintf("The launch code of the Quokka project is %s. It was set in the annex.", code)
	dbARN := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, f.Account, dbID)
	roleARN := harness.IAMRoleARN(f.Account, roleName)

	// The DB instance boots while the rest of the set-up runs.
	harness.Phase(t, "Creating DB instance %q", dbID)
	_, err := f.AWS.RDS.CreateDBInstance(&rds.CreateDBInstanceInput{ //nolint:staticcheck // The instance under test.
		DBInstanceIdentifier: aws.String(dbID),
		Engine:               aws.String("postgres"),
		DBInstanceClass:      aws.String("db.t3.micro"),
		AllocatedStorage:     aws.Int64(20),
		DBName:               aws.String(dbName),
		MasterUsername:       aws.String(dbMaster),
		MasterUserPassword:   aws.String(dbPassword),
	})
	require.NoError(t, err, "create-db-instance %s", dbID)
	t.Cleanup(func() {
		_, derr := f.AWS.RDS.DeleteDBInstance(&rds.DeleteDBInstanceInput{
			DBInstanceIdentifier: aws.String(dbID),
			SkipFinalSnapshot:    aws.Bool(true),
		})
		if derr != nil {
			if !harness.ErrorCodeIs(derr, "DBInstanceNotFound") {
				t.Logf("delete-db-instance %s: %v (left behind for manual teardown)", dbID, derr)
			}
			return
		}
		harness.WaitForDBInstanceGone(t, f.AWS, dbID)
	})

	client := harness.RDSClientVM(t, f.AWS, h, f.Env)
	instance := harness.WaitForDBInstanceAvailable(t, f.AWS, dbID)
	conn := harness.PSQLConnFor(t, instance, dbMaster, dbPassword, dbName)

	// The execution role: trusts Bedrock, reaches only this instance and bucket.
	harness.Phase(t, "Creating execution role %q", roleName)
	_, err = f.AWS.IAM.CreateRole(&iam.CreateRoleInput{
		RoleName: aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[` +
			`{"Effect":"Allow","Principal":{"Service":"bedrock.amazonaws.com"},"Action":"sts:AssumeRole"}]}`),
	})
	require.NoError(t, err, "create-role %s", roleName)
	t.Cleanup(func() {
		_, _ = f.AWS.IAM.DeleteRolePolicy(&iam.DeleteRolePolicyInput{RoleName: aws.String(roleName), PolicyName: aws.String("kb-access")})
		_, _ = f.AWS.IAM.DeleteRole(&iam.DeleteRoleInput{RoleName: aws.String(roleName)})
	})
	_, err = f.AWS.IAM.PutRolePolicy(&iam.PutRolePolicyInput{
		RoleName:   aws.String(roleName),
		PolicyName: aws.String("kb-access"),
		PolicyDocument: aws.String(fmt.Sprintf(`{"Version":"2012-10-17","Statement":[`+
			`{"Effect":"Allow","Action":["rds:DescribeDBInstances","rds-data:ExecuteStatement","rds-data:BatchExecuteStatement"],"Resource":%q},`+
			`{"Effect":"Allow","Action":["s3:ListBucket"],"Resource":"arn:aws:s3:::%s"},`+
			`{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::%s/*"}]}`, dbARN, bucket, bucket)),
	})
	require.NoError(t, err, "put-role-policy %s", roleName)

	// The database, prepared as the user guide says: extension, table, index, a
	// role with no login named after the execution role, and three grants.
	harness.Phase(t, "Preparing the database as %s", dbMaster)
	harness.PSQL(t, client, conn, fmt.Sprintf(`
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE public.chunks (id uuid PRIMARY KEY, embedding vector(%d), chunks text, metadata jsonb);
CREATE INDEX ON public.chunks USING hnsw (embedding vector_cosine_ops);
CREATE ROLE %q;
GRANT USAGE ON SCHEMA public TO %q;
GRANT SELECT, INSERT, DELETE ON public.chunks TO %q;`, dimensions, roleName, roleName, roleName))

	// The source bucket, with one document that holds the unique fact.
	harness.Phase(t, "Staging the source document in %q", bucket)
	host := "127.0.0.1"
	if len(f.Env.ServiceIPs) > 0 {
		host = f.Env.ServiceIPs[0]
	}
	s3c, err := harness.PredastoreS3Admin(host)
	require.NoError(t, err, "s3 client")
	_, err = s3c.CreateBucket(&s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err, "create-bucket %s", bucket)
	t.Cleanup(func() {
		_, _ = s3c.DeleteObject(&s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(docKey)})
		_, _ = s3c.DeleteBucket(&s3.DeleteBucketInput{Bucket: aws.String(bucket)})
	})
	_, err = s3c.PutObject(&s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(docKey),
		Body:        strings.NewReader(doc),
		ContentType: aws.String("text/plain"),
	})
	require.NoError(t, err, "put-object %s", docKey)

	rdsConfig := &bedrockagent.RdsConfiguration{
		ResourceArn:  aws.String(dbARN),
		DatabaseName: aws.String(dbName),
		TableName:    aws.String("public.chunks"),
		FieldMapping: &bedrockagent.RdsFieldMapping{
			PrimaryKeyField: aws.String("id"),
			VectorField:     aws.String("embedding"),
			TextField:       aws.String("chunks"),
			MetadataField:   aws.String("metadata"),
		},
	}
	createInput := func(name string, withSecret bool) *bedrockagent.CreateKnowledgeBaseInput {
		cfg := *rdsConfig
		if withSecret {
			cfg.CredentialsSecretArn = aws.String(fmt.Sprintf("arn:aws:secretsmanager:%s:%s:secret:kb-e2e", region, f.Account))
		}
		return &bedrockagent.CreateKnowledgeBaseInput{
			Name:    aws.String(name),
			RoleArn: aws.String(roleARN),
			StorageConfiguration: &bedrockagent.StorageConfiguration{
				Type:             aws.String(bedrockagent.KnowledgeBaseStorageTypeRds),
				RdsConfiguration: &cfg,
			},
			KnowledgeBaseConfiguration: &bedrockagent.KnowledgeBaseConfiguration{
				Type: aws.String(bedrockagent.KnowledgeBaseTypeVector),
				VectorKnowledgeBaseConfiguration: &bedrockagent.VectorKnowledgeBaseConfiguration{
					EmbeddingModelArn: aws.String(fmt.Sprintf("arn:aws:bedrock:%s::foundation-model/%s", region, embeddingModel)),
					EmbeddingModelConfiguration: &bedrockagent.EmbeddingModelConfiguration{
						BedrockEmbeddingModelConfiguration: &bedrockagent.BedrockEmbeddingModelConfiguration{
							Dimensions: aws.Int64(dimensions),
						},
					},
				},
			},
		}
	}

	t.Run("credentialsSecretArn is refused", func(t *testing.T) {
		harness.ExpectError(t, "ValidationException", func() error {
			_, e := f.AWS.BedrockAgent.CreateKnowledgeBase(createInput("kb-e2e-secret", true))
			return e
		})
	})

	// The SDK model marks credentialsSecretArn required, so the request that
	// omits it goes through the client with parameter validation removed.
	harness.Phase(t, "Creating the knowledge base")
	kb, err := f.AWS.BedrockAgentNoValidate.CreateKnowledgeBase(createInput(fmt.Sprintf("kb-e2e-%d", suffix), false))
	require.NoError(t, err, "create-knowledge-base")
	kbID := aws.StringValue(kb.KnowledgeBase.KnowledgeBaseId)
	require.NotEmpty(t, kbID)
	t.Cleanup(func() {
		_, derr := f.AWS.BedrockAgent.DeleteKnowledgeBase(&bedrockagent.DeleteKnowledgeBaseInput{KnowledgeBaseId: aws.String(kbID)})
		if derr != nil {
			if !harness.ErrorCodeIs(derr, "ResourceNotFoundException") {
				t.Logf("delete-knowledge-base %s: %v (left behind for manual teardown)", kbID, derr)
			}
			return
		}
		// The role and the instance must outlive the delete: the reaper needs both
		// to remove the knowledge base's rows.
		deadline := time.Now().Add(5 * time.Minute)
		for time.Now().Before(deadline) {
			_, gerr := f.AWS.BedrockAgent.GetKnowledgeBase(&bedrockagent.GetKnowledgeBaseInput{KnowledgeBaseId: aws.String(kbID)})
			if harness.ErrorCodeIs(gerr, "ResourceNotFoundException") {
				return
			}
			time.Sleep(5 * time.Second)
		}
		t.Logf("knowledge base %s was still deleting after 5 minutes (left behind for manual teardown)", kbID)
	})

	ds, err := f.AWS.BedrockAgent.CreateDataSource(&bedrockagent.CreateDataSourceInput{
		KnowledgeBaseId: aws.String(kbID),
		Name:            aws.String("docs"),
		DataSourceConfiguration: &bedrockagent.DataSourceConfiguration{
			Type: aws.String(bedrockagent.DataSourceTypeS3),
			S3Configuration: &bedrockagent.S3DataSourceConfiguration{
				BucketArn: aws.String("arn:aws:s3:::" + bucket),
			},
		},
		DataDeletionPolicy: aws.String(bedrockagent.DataDeletionPolicyDelete),
	})
	require.NoError(t, err, "create-data-source")
	dsID := aws.StringValue(ds.DataSource.DataSourceId)

	harness.Phase(t, "Ingesting %q", docKey)
	job, err := f.AWS.BedrockAgent.StartIngestionJob(&bedrockagent.StartIngestionJobInput{
		KnowledgeBaseId: aws.String(kbID),
		DataSourceId:    aws.String(dsID),
	})
	require.NoError(t, err, "start-ingestion-job")
	jobID := aws.StringValue(job.IngestionJob.IngestionJobId)
	harness.EventuallyErr(t, func() error {
		out, e := f.AWS.BedrockAgent.GetIngestionJob(&bedrockagent.GetIngestionJobInput{
			KnowledgeBaseId: aws.String(kbID), DataSourceId: aws.String(dsID), IngestionJobId: aws.String(jobID),
		})
		if e != nil {
			return e
		}
		status := aws.StringValue(out.IngestionJob.Status)
		if status == bedrockagent.IngestionJobStatusFailed {
			t.Fatalf("ingestion job %s failed: %v", jobID, aws.StringValueSlice(out.IngestionJob.FailureReasons))
		}
		if status != bedrockagent.IngestionJobStatusComplete {
			return fmt.Errorf("ingestion job status %s", status)
		}
		return nil
	}, 10*time.Minute, 5*time.Second)

	t.Run("retrieve returns the document", func(t *testing.T) {
		out, e := f.AWS.BedrockAgentRuntime.Retrieve(&bedrockagentruntime.RetrieveInput{
			KnowledgeBaseId: aws.String(kbID),
			RetrievalQuery:  &bedrockagentruntime.KnowledgeBaseQuery{Text: aws.String(question)},
		})
		require.NoError(t, e, "retrieve")
		require.NotEmpty(t, out.RetrievalResults, "retrieve returned nothing")
		var found bool
		for _, r := range out.RetrievalResults {
			if r.Content != nil && strings.Contains(aws.StringValue(r.Content.Text), code) &&
				r.Location != nil && r.Location.S3Location != nil &&
				strings.HasSuffix(aws.StringValue(r.Location.S3Location.Uri), docKey) {
				found = true
			}
		}
		assert.True(t, found, "no retrieved chunk carries %s from %s", code, docKey)
	})

	// The SDK's RetrievalFilter has no members, so the filtered requests are sent raw.
	retrieveWith := func(t *testing.T, filter string) []string {
		t.Helper()
		body := fmt.Sprintf(`{"retrievalQuery":{"text":%q},"retrievalConfiguration":{"vectorSearchConfiguration":{"numberOfResults":5,"filter":%s}}}`, question, filter)
		status, raw := harness.PostBedrockAgentRuntimeJSON(t, f.Env, f.AWS, "/knowledgebases/"+kbID+"/retrieve", body)
		require.Equal(t, 200, status, "filtered retrieve: %s", raw)
		var out bedrockagentruntime.RetrieveOutput
		require.NoError(t, json.Unmarshal(raw, &out))
		var uris []string
		for _, r := range out.RetrievalResults {
			if r.Location != nil && r.Location.S3Location != nil {
				uris = append(uris, aws.StringValue(r.Location.S3Location.Uri))
			}
		}
		return uris
	}
	returnsDoc := func(uris []string) bool {
		for _, uri := range uris {
			if strings.HasSuffix(uri, docKey) {
				return true
			}
		}
		return false
	}

	t.Run("a notEquals filter on a key the document lacks returns it", func(t *testing.T) {
		assert.True(t, returnsDoc(retrieveWith(t, `{"notEquals":{"key":"year","value":"2024"}}`)))
	})
	t.Run("an equals filter on the stamped source key returns the document", func(t *testing.T) {
		assert.True(t, returnsDoc(retrieveWith(t, fmt.Sprintf(`{"equals":{"key":"sourceKey","value":%q}}`, docKey))))
	})
	t.Run("an equals filter of the wrong type returns nothing", func(t *testing.T) {
		assert.Empty(t, retrieveWith(t, `{"equals":{"key":"sourceKey","value":2024}}`), "a number never equals the string source key")
	})

	t.Run("retrieve-and-generate cites the document", func(t *testing.T) {
		out, e := f.AWS.BedrockAgentRuntime.RetrieveAndGenerate(&bedrockagentruntime.RetrieveAndGenerateInput{
			Input: &bedrockagentruntime.RetrieveAndGenerateInput_{Text: aws.String(question)},
			RetrieveAndGenerateConfiguration: &bedrockagentruntime.RetrieveAndGenerateConfiguration{
				Type: aws.String(bedrockagentruntime.RetrieveAndGenerateTypeKnowledgeBase),
				KnowledgeBaseConfiguration: &bedrockagentruntime.KnowledgeBaseRetrieveAndGenerateConfiguration{
					KnowledgeBaseId: aws.String(kbID),
					ModelArn:        aws.String("meta.llama3-2-1b-instruct-v1:0"),
				},
			},
		})
		require.NoError(t, e, "retrieve-and-generate")
		require.NotNil(t, out.Output)
		assert.NotEmpty(t, aws.StringValue(out.Output.Text), "empty answer")
		var cited bool
		for _, c := range out.Citations {
			for _, ref := range c.RetrievedReferences {
				if ref.Location != nil && ref.Location.S3Location != nil &&
					strings.HasSuffix(aws.StringValue(ref.Location.S3Location.Uri), docKey) {
					cited = true
				}
			}
		}
		assert.True(t, cited, "the answer does not cite %s", docKey)
	})

	harness.Phase(t, "Deleting the data source with the DELETE policy")
	rows := func() string {
		return strings.TrimSpace(harness.PSQL(t, client, conn, "SELECT count(*) FROM public.chunks"))
	}
	require.NotEqual(t, "0", rows(), "the table holds no rows before the delete")
	_, err = f.AWS.BedrockAgent.DeleteDataSource(&bedrockagent.DeleteDataSourceInput{
		KnowledgeBaseId: aws.String(kbID), DataSourceId: aws.String(dsID),
	})
	require.NoError(t, err, "delete-data-source")
	harness.EventuallyErr(t, func() error {
		_, e := f.AWS.BedrockAgent.GetDataSource(&bedrockagent.GetDataSourceInput{
			KnowledgeBaseId: aws.String(kbID), DataSourceId: aws.String(dsID),
		})
		if harness.ErrorCodeIs(e, "ResourceNotFoundException") {
			return nil
		}
		if e != nil {
			return e
		}
		return fmt.Errorf("data source %s still exists", dsID)
	}, 10*time.Minute, 5*time.Second)

	assert.Equal(t, "0", rows(), "the delete left rows behind")
	table := strings.TrimSpace(harness.PSQL(t, client, conn, "SELECT to_regclass('public.chunks')"))
	assert.Equal(t, "chunks", strings.TrimPrefix(table, "public."), "the delete removed the customer table")
	still := harness.WaitForDBInstanceAvailable(t, f.AWS, dbID)
	assert.Equal(t, harness.DBInstanceAvailable, aws.StringValue(still.DBInstanceStatus), "the delete disturbed the instance")
}

var (
	kbHarnessOnce sync.Once
	kbHarness     *harness.Fixture
	kbHarnessErr  error
)

// requireKBHarness builds the process fixture that owns the client VM, once.
// TestMain closes it after the run.
func requireKBHarness(t *testing.T, f *Fixture) *harness.Fixture {
	t.Helper()
	kbHarnessOnce.Do(func() {
		kbHarness, kbHarnessErr = harness.NewProcessFixture(f.AWS)
	})
	require.NoError(t, kbHarnessErr, "harness fixture")
	return kbHarness
}
