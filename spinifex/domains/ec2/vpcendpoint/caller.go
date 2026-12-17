package vpcendpoint

import "context"

type callerKey struct{}

// WithCaller returns ctx carrying the caller's IAM principal ARN.
func WithCaller(ctx context.Context, principalARN string) context.Context {
	return context.WithValue(ctx, callerKey{}, principalARN)
}

// Caller returns the principal ARN WithCaller set, or "" when none was.
func Caller(ctx context.Context) string {
	arn, _ := ctx.Value(callerKey{}).(string)
	return arn
}

// WithCallerHeader adapts a service method to a handler that receives the
// caller's principal ARN from the request header, handing it on through ctx.
func WithCallerHeader[I, O any](fn func(context.Context, *I, string) (*O, error)) func(context.Context, *I, string, string) (*O, error) {
	return func(ctx context.Context, input *I, accountID, principalARN string) (*O, error) {
		return fn(WithCaller(ctx, principalARN), input, accountID)
	}
}
