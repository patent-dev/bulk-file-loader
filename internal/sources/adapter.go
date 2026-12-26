package sources

import (
	"context"
	"errors"
	"io"
	"time"
)

// Adapter defines the interface for patent office API adapters
type Adapter interface {
	// Identity
	ID() string
	Name() string

	// Credentials
	CredentialFields() []CredentialField
	SetCredentials(creds map[string]string)
	ValidateCredentials(ctx context.Context) error

	// Data fetching
	FetchProducts(ctx context.Context) ([]ProductInfo, error)
	FetchDeliveries(ctx context.Context, productID string) ([]DeliveryInfo, error)
	FetchFiles(ctx context.Context, productID, deliveryID string) ([]FileInfo, error)

	// Download
	DownloadFile(ctx context.Context, file FileInfo, dst io.Writer, progress ProgressFunc) error
}

// CredentialField defines a credential input field
type CredentialField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Type     string `json:"type"` // "text", "password"
	Required bool   `json:"required"`
	HelpText string `json:"helpText,omitempty"`
}

// ProductInfo represents product metadata from an API
type ProductInfo struct {
	ExternalID    string `json:"externalId"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	CheckSchedule string `json:"checkSchedule"` // Default cron schedule for this product
}

// DeliveryInfo represents delivery/release metadata from an API
type DeliveryInfo struct {
	ExternalID  string     `json:"externalId"`
	Name        string     `json:"name"`
	PublishedAt time.Time  `json:"publishedAt"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
}

// FileInfo represents file metadata from an API
type FileInfo struct {
	ExternalID        string    `json:"externalId"`
	FileName          string    `json:"fileName"`
	FileSize          int64     `json:"fileSize"`
	Checksum          string    `json:"checksum,omitempty"`
	ChecksumAlgorithm string    `json:"checksumAlgorithm,omitempty"`
	DownloadURI       string    `json:"downloadUri"`
	ReleasedAt        time.Time `json:"releasedAt"`
}

// ProgressFunc is called during file downloads to report progress
type ProgressFunc func(bytesWritten, totalBytes int64)

// ResumePoint is a position from which an interrupted download can be
// continued.
type ResumePoint struct {
	// Offset is the number of bytes of the file already stored; 0 downloads
	// the whole file.
	Offset int64
	// Validator is the source's identifier of the content version those
	// bytes came from (an ETag, for example), empty when it gave none.
	Validator string
}

// ResumeResult is what DownloadFileFrom reports next to its error.
type ResumeResult struct {
	// Next, after a failure, tells where a later call can continue: dst
	// then holds exactly the first Next.Offset bytes of the content version
	// Next.Validator. A failure that left dst as it was returns the resume
	// point the call was given. A zero Next means that what dst holds cannot
	// be continued and is to be discarded.
	Next ResumePoint
	// Resumes is how often a stream broke and the adapter continued it
	// within the call, whether the call then succeeded or not.
	Resumes int
}

// ErrResumeRejected is returned by DownloadFileFrom when the source cannot
// continue the download from the given resume point: the stored bytes are
// of no use and the file has to be downloaded from the start.
var ErrResumeRejected = errors.New("source cannot continue the download from the stored part")

// ResumableAdapter is an optional interface for adapters whose source can
// continue an interrupted download. The downloader then keeps the partial
// file of a failed attempt and asks for the rest; adapters without it are
// downloaded from the start on every attempt.
type ResumableAdapter interface {
	// DownloadFileFrom writes the file's bytes from from.Offset on to dst.
	// dst already holds exactly the first from.Offset bytes and is only
	// appended to, in order and each byte once. A from.Offset equal to the
	// size of the file is a complete file: the call succeeds without
	// writing.
	//
	// With an Offset above 0 it must return ErrResumeRejected unless the
	// source serves the rest of the very content version from.Validator
	// names: when the source ignores the range, when the content changed,
	// or when that cannot be checked. Bytes it wrote to dst before finding
	// that out are discarded by the caller together with the stored ones.
	//
	// progress reports the bytes of the file stored so far, from.Offset
	// included, and the size of the whole file (0 when unknown).
	//
	// checkpoint, when set, is called during the transfer, after a write to
	// dst returned, with a point the download could be continued from if
	// the process died now: dst holds exactly that many bytes, all of the
	// content version the validator names. An adapter that cannot tell
	// during the transfer does not call it.
	DownloadFileFrom(ctx context.Context, file FileInfo, from ResumePoint, dst io.Writer, progress ProgressFunc, checkpoint CheckpointFunc) (ResumeResult, error)
}

// CheckpointFunc receives a point a running download could be continued
// from.
type CheckpointFunc func(at ResumePoint)

// AdapterConfig holds configuration passed to adapters that support it
type AdapterConfig struct {
	DownloadTimeoutSeconds int
	// StallTimeoutSeconds is how long a download may receive nothing before
	// its stream is taken for dead, for adapters whose client can tell.
	StallTimeoutSeconds int
}

// ConfigurableAdapter is an optional interface for adapters that accept
// runtime configuration from the application. Adapters that do not need
// configuration can ignore this interface.
type ConfigurableAdapter interface {
	Configure(cfg AdapterConfig)
}

// AdapterError represents an error from an adapter
type AdapterError struct {
	Code    string
	Message string
	Err     error
}

func (e *AdapterError) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

func (e *AdapterError) Unwrap() error {
	return e.Err
}

// Common error codes
const (
	ErrCodeAuth          = "AUTH_ERROR"
	ErrCodeNotFound      = "NOT_FOUND"
	ErrCodeRateLimit     = "RATE_LIMITED"
	ErrCodeNetwork       = "NETWORK_ERROR"
	ErrCodeInvalidConfig = "INVALID_CONFIG"
)

// NewAdapterError creates a new adapter error
func NewAdapterError(code, message string, err error) *AdapterError {
	return &AdapterError{
		Code:    code,
		Message: message,
		Err:     err,
	}
}
