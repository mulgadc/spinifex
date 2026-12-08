package objectprovider

import (
	"context"
	"fmt"
)

// ListAll reads every page of a listing and returns all objects and common
// prefixes. A store that reports truncation with no token is an error, because
// the first pages alone would look like a complete answer. A token that does
// was already used is an error, and ctx stops a listing that never ends.
func ListAll(ctx context.Context, store ObjectStore, req ListObjectsRequest) ([]Object, []string, error) {
	var objects []Object
	var prefixes []string
	seen := map[string]bool{req.ContinuationToken: true}

	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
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
		if seen[resp.NextContinuationToken] {
			return nil, nil, fmt.Errorf("listing %s/%s returned a continuation token it already used", req.Bucket, req.Prefix)
		}
		seen[resp.NextContinuationToken] = true
		req.ContinuationToken = resp.NextContinuationToken
	}
}
