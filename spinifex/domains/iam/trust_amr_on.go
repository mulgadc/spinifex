//go:build hostedlab

package iam

// MethodConditions is true when trust policies may hold the :amr condition.
const MethodConditions = true

const webIdentityOperators = "StringEquals, StringLike and " + ConditionForAnyValueStringEquals + " on the provider's :amr key"
