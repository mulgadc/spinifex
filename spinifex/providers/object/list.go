package objectprovider

import (
	"context"
	"fmt"
)

// maxListPages turns a store that never stops reporting truncation into an
// error instead of a hang. At the default page size it is ten million objects.
const maxListPages = 10000

// ListAll reads every page of a listing and returns all objects and common
// prefixes. A store that reports truncation with no token is an error, because
// the first pages alone would look like a complete answer.
func ListAll(ctx context.Context, store ObjectStore, req ListObjectsRequest) ([]Object, []string, error) {
	var objects []Object
	var prefixes []string

	for range maxListPages {
		resp, err := store.ListObjects(ctx, req)
		if err != nil {
			return nil, nil, err
		}
		objects = append(objects, resp.Objects...)
		prefixes = append(prefixes, resp.CommonPrefixes...)

		if !resp.IsTruncated {
			return objects, prefixes, nil
		}
		if resp.NextContinuationToken == "" {
			return nil, nil, fmt.Errorf("listing %s/%s reported truncation with no continuation token", req.Bucket, req.Prefix)
		}
		req.ContinuationToken = resp.NextContinuationToken
	}
	return nil, nil, fmt.Errorf("listing %s/%s did not finish within %d pages", req.Bucket, req.Prefix, maxListPages)
}
