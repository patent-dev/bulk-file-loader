package epo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/patent-dev/bulk-file-loader/internal/sources"
	bdds "github.com/patent-dev/epo-bdds"
)

const (
	SourceID   = "epo-bdds"
	SourceName = "EPO BDDS"
)

// Adapter implements the sources.Adapter interface for EPO BDDS
type Adapter struct {
	client       *bdds.Client
	credentials  map[string]string
	stallTimeout int

	// download replaces the client's DownloadFileResumable in tests.
	download downloadFunc
}

type downloadFunc func(ctx context.Context, productID, deliveryID, fileID int, dst io.Writer, opts *bdds.DownloadOptions) (*bdds.DownloadResult, error)

// New creates a new EPO BDDS adapter
func New() *Adapter {
	return &Adapter{
		credentials: make(map[string]string),
	}
}

// ID returns the source identifier
func (a *Adapter) ID() string {
	return SourceID
}

// Name returns the human-readable source name
func (a *Adapter) Name() string {
	return SourceName
}

// CredentialFields returns the required credential fields
func (a *Adapter) CredentialFields() []sources.CredentialField {
	return []sources.CredentialField{
		{
			Key:      "username",
			Label:    "Username",
			Type:     "text",
			Required: true,
			HelpText: "Your EPO BDDS username",
		},
		{
			Key:      "password",
			Label:    "Password",
			Type:     "password",
			Required: true,
			HelpText: "Your EPO BDDS password",
		},
	}
}

// Configure applies runtime configuration from the application
func (a *Adapter) Configure(cfg sources.AdapterConfig) {
	a.stallTimeout = cfg.StallTimeoutSeconds
	a.client = nil
}

// NewInstance returns an independent, unconfigured adapter of the same kind,
// used to test credentials without touching this one.
func (a *Adapter) NewInstance() sources.Adapter { return New() }

// SetCredentials sets the credentials for the adapter
func (a *Adapter) SetCredentials(creds map[string]string) {
	a.credentials = creds
	a.client = nil // Reset client to force re-creation with new credentials
}

// ValidateCredentials tests if the credentials are valid
func (a *Adapter) ValidateCredentials(ctx context.Context) error {
	client, err := a.getClient()
	if err != nil {
		return err
	}

	// Try to list products to validate credentials
	_, err = client.ListProducts(ctx)
	if err != nil {
		return sources.NewAdapterError(sources.ErrCodeAuth, "Failed to authenticate with EPO BDDS", err)
	}

	return nil
}

// FetchProducts fetches all available products
func (a *Adapter) FetchProducts(ctx context.Context) ([]sources.ProductInfo, error) {
	client, err := a.getClient()
	if err != nil {
		return nil, err
	}

	products, err := client.ListProducts(ctx)
	if err != nil {
		return nil, sources.NewAdapterError(sources.ErrCodeNetwork, "Failed to fetch products", err)
	}

	result := make([]sources.ProductInfo, 0, len(products))
	for _, p := range products {
		result = append(result, sources.ProductInfo{
			ExternalID:    strconv.Itoa(p.ID),
			Name:          p.Name,
			Description:   p.Description,
			CheckSchedule: "0 6 * * *", // Default: 6 AM daily
		})
	}

	return result, nil
}

// FetchDeliveries fetches deliveries for a product
func (a *Adapter) FetchDeliveries(ctx context.Context, productID string) ([]sources.DeliveryInfo, error) {
	client, err := a.getClient()
	if err != nil {
		return nil, err
	}

	pid, err := strconv.Atoi(productID)
	if err != nil {
		return nil, sources.NewAdapterError(sources.ErrCodeInvalidConfig, "Invalid product ID", err)
	}

	product, err := client.GetProduct(ctx, pid)
	if err != nil {
		return nil, sources.NewAdapterError(sources.ErrCodeNetwork, "Failed to fetch product", err)
	}

	result := make([]sources.DeliveryInfo, 0, len(product.Deliveries))
	for _, d := range product.Deliveries {
		info := sources.DeliveryInfo{
			ExternalID:  strconv.Itoa(d.DeliveryID),
			Name:        d.DeliveryName,
			PublishedAt: d.DeliveryPublicationDatetime,
		}
		if d.DeliveryExpiryDatetime != nil {
			info.ExpiresAt = d.DeliveryExpiryDatetime
		}
		result = append(result, info)
	}

	return result, nil
}

// FetchFiles fetches files for a delivery
func (a *Adapter) FetchFiles(ctx context.Context, productID, deliveryID string) ([]sources.FileInfo, error) {
	client, err := a.getClient()
	if err != nil {
		return nil, err
	}

	pid, err := strconv.Atoi(productID)
	if err != nil {
		return nil, sources.NewAdapterError(sources.ErrCodeInvalidConfig, "Invalid product ID", err)
	}

	product, err := client.GetProduct(ctx, pid)
	if err != nil {
		return nil, sources.NewAdapterError(sources.ErrCodeNetwork, "Failed to fetch product", err)
	}

	// Find the delivery
	var delivery *bdds.Delivery
	for _, d := range product.Deliveries {
		if strconv.Itoa(d.DeliveryID) == deliveryID {
			delivery = d
			break
		}
	}

	if delivery == nil {
		return nil, sources.NewAdapterError(sources.ErrCodeNotFound, "Delivery not found", nil)
	}

	result := make([]sources.FileInfo, 0, len(delivery.Files))
	for _, f := range delivery.Files {
		// Parse file size from string (e.g., "1.5 GB")
		fileSize := parseFileSize(f.FileSize)

		result = append(result, sources.FileInfo{
			ExternalID:        strconv.Itoa(f.FileID),
			FileName:          f.FileName,
			FileSize:          fileSize,
			Checksum:          f.FileChecksum,
			ChecksumAlgorithm: "md5", // EPO uses MD5
			DownloadURI:       fmt.Sprintf("%d/%d/%d", pid, delivery.DeliveryID, f.FileID),
			ReleasedAt:        f.FilePublicationDatetime,
		})
	}

	return result, nil
}

// DownloadFile downloads a file
func (a *Adapter) DownloadFile(ctx context.Context, file sources.FileInfo, dst io.Writer, progress sources.ProgressFunc) error {
	_, err := a.DownloadFileFrom(ctx, file, sources.ResumePoint{}, dst, progress, nil)
	return err
}

// strongETag reports whether etag can guard a range request (If-Range).
func strongETag(etag string) bool {
	return etag != "" && !strings.HasPrefix(etag, "W/")
}

// DownloadFileFrom downloads a file, or the rest of one whose first
// from.Offset bytes dst already holds. BDDS resets a download stream after
// 30 minutes; the client continues a broken stream with a range request
// within the call, and when it gives up, the returned resume point lets a
// later call continue.
//
// The stored bytes are only continued under the ETag they came with, sent as
// If-Range: BDDS replaces files without notice, and without the ETag nothing
// would tell the rest of a new file from the rest of the old one.
//
// With checkpoint set, every write is reported as a point the download can
// be continued from, as long as BDDS sent a strong ETag with the stream.
func (a *Adapter) DownloadFileFrom(ctx context.Context, file sources.FileInfo, from sources.ResumePoint, dst io.Writer, progress sources.ProgressFunc, checkpoint sources.CheckpointFunc) (sources.ResumeResult, error) {
	download := a.download
	if download == nil {
		client, err := a.getClient()
		if err != nil {
			return sources.ResumeResult{Next: from}, err
		}
		download = client.DownloadFileResumable
	}

	// Parse product, delivery, file IDs from download URI
	var productID, deliveryID, fileID int
	if _, err := fmt.Sscanf(file.DownloadURI, "%d/%d/%d", &productID, &deliveryID, &fileID); err != nil {
		return sources.ResumeResult{Next: from}, sources.NewAdapterError(sources.ErrCodeInvalidConfig, "Invalid download URI", err)
	}
	if from.Offset > 0 && !strongETag(from.Validator) {
		return sources.ResumeResult{}, fmt.Errorf("%w: no ETag stored for the first %d bytes", sources.ErrResumeRejected, from.Offset)
	}

	// The client announces every stream before it writes its first byte:
	// the ETag of the file the stream belongs to, and that another stream
	// began. Each one after the first follows a cut.
	streams := 0
	etag := ""
	// Without a Restart function the client leaves dst alone when BDDS
	// sends the whole file instead of the range, and reports the resume as
	// rejected. So whatever this call writes continues from.Offset.
	_, err := download(ctx, productID, deliveryID, fileID, dst, &bdds.DownloadOptions{
		Offset: from.Offset,
		ETag:   from.Validator,
		Stream: func(s bdds.DownloadStream) {
			streams++
			etag = s.ETag
		},
		Progress: func(bytesWritten, totalBytes int64) {
			if progress != nil {
				progress(bytesWritten, max(totalBytes, 0))
			}
			if checkpoint != nil && etag != "" {
				checkpoint(sources.ResumePoint{Offset: bytesWritten, Validator: etag})
			}
		},
	})
	if err == nil {
		return sources.ResumeResult{Resumes: max(streams-1, 0)}, nil
	}
	res, err := failed(err, from)
	res.Resumes = max(streams-1, 0)
	if streams > 0 && res.Next.Validator != etag {
		// The ETag came only with a later response than the first bytes:
		// nothing tells that they are of the same file.
		res.Next = sources.ResumePoint{}
	}
	return res, err
}

// failed maps a failed client call to what dst holds afterwards; from is
// what it held before the call.
func failed(err error, from sources.ResumePoint) (sources.ResumeResult, error) {
	var interrupted *bdds.DownloadInterruptedError
	var rejected *bdds.ResumeRejectedError
	var destination *bdds.DestinationError
	switch {
	case errors.As(err, &rejected):
		return sources.ResumeResult{}, fmt.Errorf("%w: %w", sources.ErrResumeRejected, err)
	case errors.As(err, &destination):
		// What dst holds now is unknown.
		return sources.ResumeResult{}, downloadError(err)
	case errors.As(err, &interrupted):
		// dst holds a clean prefix; its length and ETag are the error's,
		// whatever the call was given. Only a strong ETag can guard a
		// range request: without one the bytes cannot be continued.
		if !strongETag(interrupted.ETag) {
			return sources.ResumeResult{}, downloadError(err)
		}
		return sources.ResumeResult{Next: sources.ResumePoint{Offset: interrupted.Offset, Validator: interrupted.ETag}}, downloadError(err)
	}
	// Any other error: the call did not touch dst.
	return sources.ResumeResult{Next: from}, downloadError(err)
}

// getClient returns or creates the BDDS client
func (a *Adapter) getClient() (*bdds.Client, error) {
	if a.client != nil {
		return a.client, nil
	}

	username := a.credentials["username"]
	password := a.credentials["password"]

	if username == "" || password == "" {
		return nil, sources.NewAdapterError(sources.ErrCodeInvalidConfig, "Missing credentials", nil)
	}

	// For a download the client's timeout is how long the server may send
	// nothing before the stream is taken for dead and continued; the
	// transfer as a whole is bounded by the downloader. Other requests are
	// limited by it as a whole.
	timeout := a.stallTimeout
	if timeout == 0 {
		timeout = 120
	}

	client, err := bdds.NewClient(&bdds.Config{
		Username: username,
		Password: password,
		Timeout:  time.Duration(timeout) * time.Second,
	})
	if err != nil {
		return nil, sources.NewAdapterError(sources.ErrCodeAuth, "Failed to create client", err)
	}

	a.client = client
	return client, nil
}

// parseFileSize parses a human-readable file size string to bytes
func parseFileSize(sizeStr string) int64 {
	// Simple implementation - EPO returns sizes like "1.5 GB", "500 MB"
	var size float64
	var unit string
	_, err := fmt.Sscanf(sizeStr, "%f %s", &size, &unit)
	if err != nil {
		return 0
	}

	multipliers := map[string]float64{
		"B":  1,
		"KB": 1024,
		"MB": 1024 * 1024,
		"GB": 1024 * 1024 * 1024,
		"TB": 1024 * 1024 * 1024 * 1024,
	}

	if mult, ok := multipliers[strings.ToUpper(unit)]; ok {
		return int64(size * mult)
	}

	return 0
}

// downloadError maps the client's typed errors to adapter error codes, so the
// download queue can tell permanent failures from transient ones.
func downloadError(err error) error {
	var authErr *bdds.AuthError
	var notFound *bdds.NotFoundError
	var rateLimit *bdds.RateLimitError
	switch {
	case errors.As(err, &authErr):
		return sources.NewAdapterError(sources.ErrCodeAuth, "EPO BDDS rejected the credentials", err)
	case errors.As(err, &notFound):
		return sources.NewAdapterError(sources.ErrCodeNotFound, "File not found on EPO BDDS", err)
	case errors.As(err, &rateLimit):
		return sources.NewAdapterError(sources.ErrCodeRateLimit, "Rate limited by EPO BDDS", err)
	}
	return err
}
