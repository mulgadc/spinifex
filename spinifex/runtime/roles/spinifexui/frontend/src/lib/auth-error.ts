// AWS error codes that indicate the credentials themselves are stale or
// invalid, as opposed to authorization denials. Signature errors are left out:
// clock skew and a rewritten request path also cause them.
const AUTH_ERROR_CODES = new Set([
  "InvalidClientTokenId",
  "AuthFailure",
  "MissingAuthenticationToken",
  "UnrecognizedClientException",
  "ExpiredToken",
  "ExpiredTokenException",
  // S3/predastore reports a stale key as InvalidAccessKeyId rather than the
  // gateway's InvalidClientTokenId.
  "InvalidAccessKeyId",
])

// The boundary for a caught value: anything can be thrown, so this predicate is
// what gives one a shape.
// oxlint-disable-next-line anti-slop/no-unknown-parameters -- classifies arbitrary caught values
function hasErrorCode(err: unknown): err is { name: string } {
  return (
    typeof err === "object" &&
    err !== null &&
    "name" in err &&
    typeof err.name === "string"
  )
}

// AWS error codes for a request the caller is not allowed to make.
const DENIED_ERROR_CODES = new Set([
  "UnauthorizedOperation",
  "AccessDenied",
  "AccessDeniedException",
])

// isAuthorizationDenied reports whether the caller's policy refused the request,
// as opposed to an outage or stale credentials.
// oxlint-disable-next-line anti-slop/no-unknown-parameters -- classifies query errors of any shape
export function isAuthorizationDenied(err: unknown): boolean {
  return hasErrorCode(err) && DENIED_ERROR_CODES.has(err.name)
}

// retryUnlessDenied keeps the default three retries but fails a denied read at
// once, so its card shows the denial while the other cards load.
export function retryUnlessDenied(failureCount: number, error: Error): boolean {
  return !isAuthorizationDenied(error) && failureCount < 3
}

// isStaleCredentialsError reports whether an error came from stale or invalid
// credentials, keying off the AWS error code (err.name) rather than the message
// or bare HTTP status. Both SDK errors and signed-fetch errors expose the code
// on `name`.
// oxlint-disable-next-line anti-slop/no-unknown-parameters -- called from catch blocks and cache handlers
export function isStaleCredentialsError(err: unknown): boolean {
  return hasErrorCode(err) && AUTH_ERROR_CODES.has(err.name)
}
