package common

import "errors"

var (
	// ErrMissingDependency indicates a required external executable (ffmpeg, curl, wget, aria2c) is unavailable.
	ErrMissingDependency = errors.New("missing external dependency")

	// ErrExtraction indicates URL extraction failed or no extractor matched.
	ErrExtraction = errors.New("extraction failed")

	// ErrPartialSuccess indicates a batch or playlist finished with both successes and failures.
	ErrPartialSuccess = errors.New("completed with partial failures")
)
