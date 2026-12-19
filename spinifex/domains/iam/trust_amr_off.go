//go:build !hostedlab

package iam

// MethodConditions is true when trust policies may hold the :amr condition.
const MethodConditions = false

const webIdentityOperators = "StringEquals and StringLike"
