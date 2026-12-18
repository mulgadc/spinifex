package s3dump

import "time"

// SetMultipartLimits sets the multipart threshold, the minimum part size and
// the complete deadline of opts, so that a test writes no 5 GiB object.
func SetMultipartLimits(opts *LoadOptions, above, minPart int64, deadline func(int64) time.Duration) {
	opts.multipartAbove, opts.minPart, opts.deadline = above, minPart, deadline
}

var (
	PartSize         = partSize
	CompleteDeadline = completeDeadline
)
