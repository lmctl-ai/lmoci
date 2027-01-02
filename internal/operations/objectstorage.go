// SPDX-License-Identifier: MIT

package operations

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
)

const uploadPartSize int64 = 128 << 20
const maxUploadSize int64 = 1 << 40
const partTries = 4
const partTimeout = 5 * time.Minute

var partRetryDelay = 5 * time.Second // shorter in tests

// This local operation is cataloged alongside the SDK methods. The binary
// body comes only from file sections opened after the live mutation gate.
type uploadFileRequest struct {
	NamespaceName string            `contributesTo:"path" name:"namespaceName" mandatory:"true"`
	BucketName    string            `contributesTo:"path" name:"bucketName" mandatory:"true"`
	ObjectName    string            `contributesTo:"path" name:"objectName" mandatory:"true"`
	FilePath      string            `contributesTo:"local" name:"filePath" mandatory:"true"`
	Sha256        string            `contributesTo:"local" name:"sha256" mandatory:"true"`
	Metadata      map[string]string `contributesTo:"body" name:"metadata"`
}

var metadataKey = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

func validateStorageRequest(operation string, request reflect.Value) string {
	switch operation {
	case "CreateBucket":
		details := request.FieldByName("CreateBucketDetails").Addr().Interface().(*objectstorage.CreateBucketDetails)
		if details.PublicAccessType != "" && details.PublicAccessType != objectstorage.CreateBucketDetailsPublicAccessTypeNopublicaccess {
			return "private_bucket_required"
		}
		details.PublicAccessType = objectstorage.CreateBucketDetailsPublicAccessTypeNopublicaccess
	case "UploadFile":
		req := request.Interface().(uploadFileRequest)
		if b, err := hex.DecodeString(req.Sha256); err != nil || len(b) != sha256.Size {
			return "invalid_file_sha256"
		}
		for key, value := range req.Metadata {
			if !metadataKey.MatchString(key) || key == "sha256" || key == "multipart-sha256" ||
				len(value) > 1024 || strings.ContainsAny(value, "\r\n\x00") {
				return "invalid_object_metadata"
			}
		}
	}
	return ""
}

// In this request body, unlike in headers, the SDK does not add the prefix, and
// OCI refuses a key without it (400 InvalidMetadata).
func wireMetadata(metadata map[string]string) map[string]string {
	wire := make(map[string]string, len(metadata))
	for key, value := range metadata {
		wire["opc-meta-"+key] = value
	}
	return wire
}

func headData(r objectstorage.HeadObjectResponse) map[string]any {
	meta := make(map[string]string, len(r.OpcMeta))
	for k, v := range r.OpcMeta {
		meta[strings.ToLower(k)] = v
	}
	return map[string]any{"etag": r.ETag, "contentLength": r.ContentLength, "metadata": meta,
		"multipartSha256": r.OpcMultipartSha256, "sha256": r.OpcContentSha256, "versionId": r.VersionId}
}

type filePart struct {
	offset, size int64
	sha256       string
}

// Hash the exact file slices used during upload. This scans without buffering
// more than one Copy buffer and rejects a checksum mismatch before mutation.
func hashFile(ctx context.Context, file *os.File, size int64, expected string) ([]filePart, string, error) {
	full, composite := sha256.New(), sha256.New()
	var parts []filePart
	buffer := make([]byte, 128<<10)
	for offset := int64(0); offset < size; offset += uploadPartSize {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		length := min(uploadPartSize, size-offset)
		hash := sha256.New()
		n, err := io.CopyBuffer(io.MultiWriter(full, hash), io.NewSectionReader(file, offset, length), buffer)
		if err != nil || n != length {
			return nil, "", io.ErrUnexpectedEOF
		}
		partHash := hash.Sum(nil)
		composite.Write(partHash)
		parts = append(parts, filePart{offset, length, base64.StdEncoding.EncodeToString(partHash)})
	}
	if !strings.EqualFold(expected, hex.EncodeToString(full.Sum(nil))) {
		return nil, "", errors.New("digest differs")
	}
	return parts, base64.StdEncoding.EncodeToString(composite.Sum(nil)) + "-" + strconv.Itoa(len(parts)), nil
}

func statusIs(err error, status int) bool {
	var service common.ServiceError
	return errors.As(err, &service) && service.GetHTTPStatusCode() == status
}

func partRetryable(err error) bool {
	var service common.ServiceError
	if !errors.As(err, &service) {
		return true // no answer at all
	}
	status := service.GetHTTPStatusCode()
	return status == 408 || status == 429 || status >= 500
}

// If a hard kill or a lost initiation reply left an unfinished upload, stop
// before creating another. The list response carries no ownership metadata,
// so automatic abort is limited to IDs returned to this invocation by create.
func checkPendingUpload(ctx context.Context, client *objectstorage.ObjectStorageClient, input uploadFileRequest, meta common.RequestMetadata) result {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req := objectstorage.ListMultipartUploadsRequest{
		NamespaceName: &input.NamespaceName, BucketName: &input.BucketName, RequestMetadata: meta,
	}
	seen := make(map[string]bool)
	for page := 0; page < 1000; page++ {
		attempt, stop := context.WithTimeout(ctx, 20*time.Second)
		listed, err := client.ListMultipartUploads(attempt, req)
		stop()
		if err != nil {
			return classifyError(ctx, err, false)
		}
		for _, upload := range listed.Items {
			if upload.Object != nil && *upload.Object == input.ObjectName {
				out := reject("multipart_upload_pending")
				out.Data = map[string]any{"uploadId": upload.UploadId}
				return out
			}
		}
		if listed.OpcNextPage == nil || *listed.OpcNextPage == "" {
			return result{OK: true}
		}
		cursor := *listed.OpcNextPage
		if seen[cursor] {
			return reject("pagination_invalid_cursor")
		}
		seen[cursor] = true
		req.Page = &cursor
	}
	return reject("pagination_limit")
}

func uploadFile(parent context.Context, rawClient any, input uploadFileRequest) (out result) {
	client, ok := rawClient.(*objectstorage.ObjectStorageClient)
	if !ok {
		return reject("oci_client_unavailable")
	}
	info, err := os.Stat(input.FilePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxUploadSize {
		return reject("invalid_upload_file")
	}
	file, err := os.Open(input.FilePath)
	if err != nil {
		return reject("invalid_upload_file")
	}
	defer file.Close()
	if current, err := file.Stat(); err != nil || !os.SameFile(info, current) || current.Size() != info.Size() {
		return reject("invalid_upload_file")
	}
	ctx, cancel := context.WithTimeout(parent, 6*time.Hour)
	defer cancel()
	parts, digest, err := hashFile(ctx, file, info.Size(), input.Sha256)
	if err != nil {
		return reject("upload_file_checksum_mismatch")
	}
	ns, bucket, object := &input.NamespaceName, &input.BucketName, &input.ObjectName
	policy := common.NoRetryPolicy()
	reqMeta := common.RequestMetadata{RetryPolicy: &policy}
	checked, stop := context.WithTimeout(ctx, 20*time.Second)
	found, err := client.GetBucket(checked, objectstorage.GetBucketRequest{NamespaceName: ns, BucketName: bucket, RequestMetadata: reqMeta})
	stop()
	if err != nil {
		return classifyError(ctx, err, false)
	}
	if found.PublicAccessType != objectstorage.BucketPublicAccessTypeNopublicaccess {
		return reject("private_bucket_required")
	}
	if pending := checkPendingUpload(ctx, client, input, reqMeta); !pending.OK {
		return pending
	}
	if input.Metadata == nil {
		input.Metadata = make(map[string]string, 2)
	}
	input.Metadata["sha256"] = strings.ToLower(input.Sha256)
	input.Metadata["multipart-sha256"] = digest
	noExisting := common.String("*")
	createdCtx, stop := context.WithTimeout(ctx, 20*time.Second)
	created, err := client.CreateMultipartUpload(createdCtx, objectstorage.CreateMultipartUploadRequest{
		NamespaceName: ns, BucketName: bucket, IfNoneMatch: noExisting, RequestMetadata: reqMeta,
		OpcChecksumAlgorithm: objectstorage.CreateMultipartUploadOpcChecksumAlgorithmSha256,
		CreateMultipartUploadDetails: objectstorage.CreateMultipartUploadDetails{Object: object, Metadata: wireMetadata(input.Metadata),
			ContentType: common.String("application/octet-stream")},
	})
	stop()
	if err != nil {
		// Never repeat an ambiguous initiation; list in-progress uploads to
		// reconcile a provider-side upload whose ID was not returned.
		out := classifyError(ctx, err, false)
		if out.Error.Status == 0 || out.Error.Status >= 500 {
			out.Error.Code = "upload_initiation_uncertain"
		}
		return out
	}
	id := created.UploadId
	if id == nil || *id == "" {
		return reject("upload_initiation_uncertain")
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer done()
		_, err := client.AbortMultipartUpload(cleanup, objectstorage.AbortMultipartUploadRequest{
			NamespaceName: ns, BucketName: bucket, ObjectName: object, UploadId: id, RequestMetadata: reqMeta,
		})
		if err != nil && !statusIs(err, 404) {
			out.Data = map[string]any{"uploadId": id, "abortFailed": true}
		}
	}()
	// The SDK's own client ends every request after 60 s, body included; a part
	// on a slow line needs longer. Each request here has its own deadline.
	if h, ok := client.HTTPClient.(*http.Client); ok {
		long := *h
		long.Timeout = partTimeout
		client.HTTPClient = &long
	}
	etags := make([]objectstorage.CommitMultipartUploadPartDetails, 0, len(parts))
	for index, part := range parts {
		// No SDK retries: the stream would be consumed. Each new section
		// starts at its original offset without loading that section in RAM.
		// A part is replaced when its number is sent again, so a lost or late
		// answer costs this part only. A refusal (4xx but 408 and 429) is final.
		var r objectstorage.UploadPartResponse
		var err error
		for try := 1; ; try++ {
			partCtx, done := context.WithTimeout(ctx, partTimeout)
			r, err = client.UploadPart(partCtx, objectstorage.UploadPartRequest{
				NamespaceName: ns, BucketName: bucket, ObjectName: object, UploadId: id, UploadPartNum: common.Int(index + 1),
				ContentLength: common.Int64(part.size), UploadPartBody: io.NopCloser(io.NewSectionReader(file, part.offset, part.size)),
				OpcChecksumAlgorithm: objectstorage.UploadPartOpcChecksumAlgorithmSha256, OpcContentSha256: &part.sha256,
				RequestMetadata: reqMeta,
			})
			done()
			if err == nil || try == partTries || ctx.Err() != nil || !partRetryable(err) {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(try) * partRetryDelay):
			}
		}
		if err != nil {
			return classifyError(ctx, err, false)
		}
		if r.OpcContentSha256 == nil || *r.OpcContentSha256 != part.sha256 || r.ETag == nil || *r.ETag == "" {
			return reject("upload_part_checksum_mismatch")
		}
		etags = append(etags, objectstorage.CommitMultipartUploadPartDetails{PartNum: common.Int(index + 1), Etag: r.ETag})
	}
	commitCtx, done := context.WithTimeout(ctx, 2*time.Minute)
	r, err := client.CommitMultipartUpload(commitCtx, objectstorage.CommitMultipartUploadRequest{
		NamespaceName: ns, BucketName: bucket, ObjectName: object, UploadId: id, IfNoneMatch: noExisting,
		CommitMultipartUploadDetails: objectstorage.CommitMultipartUploadDetails{PartsToCommit: etags}, RequestMetadata: reqMeta,
	})
	done()
	if err != nil {
		out := classifyError(ctx, err, false)
		if out.Error.Status == 0 || out.Error.Status >= 500 {
			out.Error.Code = "upload_commit_uncertain"
		}
		return out
	}
	committed = true
	if r.OpcMultipartSha256 == nil || *r.OpcMultipartSha256 != digest || r.ETag == nil || *r.ETag == "" {
		return reject("upload_object_checksum_mismatch")
	}
	return result{OK: true, Data: map[string]any{
		"etag": r.ETag, "contentLength": info.Size(), "metadata": input.Metadata, "multipartSha256": digest,
	}}
}
