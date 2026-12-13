// Copyright 2021 Nitric Pty Ltd.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/nitrictech/nitric/cloud/common/deploy/resources"
	"github.com/nitrictech/nitric/cloud/common/deploy/tags"
	"github.com/nitrictech/nitric/cloud/gcp/runtime/env"

	"cloud.google.com/go/storage"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iamcredentials/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"

	content "github.com/nitrictech/nitric/cloud/common/runtime/storage"
	ifaces_gcloud_storage "github.com/nitrictech/nitric/cloud/gcp/ifaces/gcloud_storage"
	grpc_errors "github.com/nitrictech/nitric/core/pkg/grpc/errors"
	storagePb "github.com/nitrictech/nitric/core/pkg/proto/storage/v1"
)

// bucketRefreshInterval is the minimum time between bucket listings. It stops a
// bucket name that doesn't exist, or a listing that keeps failing, from
// re-listing every bucket in the project on every request.
const bucketRefreshInterval = 10 * time.Second

// bucketListTimeout bounds a single listing of the project's buckets.
const bucketListTimeout = 30 * time.Second

var errBucketNotFound = errors.New("bucket not found")

type StorageStorageService struct {
	// plugin.UnimplementedStoragePlugin
	client    ifaces_gcloud_storage.StorageClient
	projectID string

	// refreshes shares one in-flight bucket listing between concurrent callers.
	refreshes singleflight.Group
	// refreshLimiter permits at most one bucket listing per bucketRefreshInterval.
	refreshLimiter *rate.Limiter

	bucketsMu sync.RWMutex
	// buckets maps nitric bucket names to their GCS handles. It is nil until a listing succeeds.
	buckets map[string]ifaces_gcloud_storage.BucketHandle
	// lastRefreshErr is the result of the most recent listing, returned while further listings are rate limited.
	lastRefreshErr error
}

var _ storagePb.StorageServer = &StorageStorageService{}

func newStorageService(client ifaces_gcloud_storage.StorageClient, projectID string) *StorageStorageService {
	return &StorageStorageService{
		client:         client,
		projectID:      projectID,
		refreshLimiter: rate.NewLimiter(rate.Every(bucketRefreshInterval), 1),
	}
}

func (s *StorageStorageService) cachedBucket(name string) (ifaces_gcloud_storage.BucketHandle, bool) {
	s.bucketsMu.RLock()
	defer s.bucketsMu.RUnlock()

	bucket, ok := s.buckets[name]
	return bucket, ok
}

// getBucketByName returns the handle for a nitric bucket. A name missing from
// the cache triggers a new listing, so buckets labeled after the first listing
// are still found.
func (s *StorageStorageService) getBucketByName(ctx context.Context, name string) (ifaces_gcloud_storage.BucketHandle, error) {
	if bucket, ok := s.cachedBucket(name); ok {
		return bucket, nil
	}

	refresh := s.refreshes.DoChan("buckets", func() (any, error) {
		return nil, s.refreshBuckets(ctx)
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-refresh:
		if result.Err != nil {
			return nil, result.Err
		}
	}

	if bucket, ok := s.cachedBucket(name); ok {
		return bucket, nil
	}

	return nil, fmt.Errorf("%w: %s", errBucketNotFound, name)
}

// refreshBuckets replaces the bucket cache with a fresh listing, unless one ran
// within the last bucketRefreshInterval, in which case it returns that listing's error.
func (s *StorageStorageService) refreshBuckets(ctx context.Context) error {
	if !s.refreshLimiter.Allow() {
		s.bucketsMu.RLock()
		defer s.bucketsMu.RUnlock()
		return s.lastRefreshErr
	}

	// The listing is shared with other callers, so the first caller cancelling must not abort it.
	listCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bucketListTimeout)
	defer cancel()

	buckets, err := s.listStackBuckets(listCtx)

	s.bucketsMu.Lock()
	defer s.bucketsMu.Unlock()

	s.lastRefreshErr = err
	if err == nil {
		s.buckets = buckets
	}

	return err
}

// listStackBuckets returns every bucket in the project that this stack deployed as a nitric bucket, keyed by nitric name.
func (s *StorageStorageService) listStackBuckets(ctx context.Context) (map[string]ifaces_gcloud_storage.BucketHandle, error) {
	stackID := env.GetNitricStackID()
	nameKey := tags.GetResourceNameKey(stackID)
	typeKey := tags.GetResourceTypeKey(stackID)

	buckets := make(map[string]ifaces_gcloud_storage.BucketHandle)
	iter := s.client.Buckets(ctx, s.projectID)
	for {
		attrs, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return buckets, nil
		}
		if err != nil {
			return nil, fmt.Errorf("unable to list buckets: %w", err)
		}

		name, hasName := attrs.Labels[nameKey]
		if hasName && attrs.Labels[typeKey] == string(resources.Bucket) {
			buckets[name] = s.client.Bucket(attrs.Name)
		}
	}
}

// bucketLookupError converts an error from getBucketByName into a gRPC error with a matching status code.
func bucketLookupError(newErr grpc_errors.ScopedErrorFactory, err error) error {
	switch {
	case errors.Is(err, errBucketNotFound):
		return newErr(codes.NotFound, "unable to locate bucket", err)
	case errors.Is(err, context.Canceled):
		return newErr(codes.Canceled, "bucket lookup cancelled", err)
	case errors.Is(err, context.DeadlineExceeded):
		return newErr(codes.DeadlineExceeded, "timed out listing buckets", err)
	case isPermissionDenied(err):
		return newErr(codes.PermissionDenied, "unable to list buckets, does this service have storage.buckets.list permission?", err)
	default:
		return newErr(codes.Unavailable, "unable to list buckets", err)
	}
}

// isPermissionDenied returns true if the given error is a Google API error with a StatusForbidden code
func isPermissionDenied(err error) bool {
	var ee *googleapi.Error
	if errors.As(err, &ee) {
		return ee.Code == http.StatusForbidden
	}
	return false
}

/**
 * Retrieves a previously stored object from a Google Cloud Storage Bucket
 */
func (s *StorageStorageService) Read(ctx context.Context, req *storagePb.StorageReadRequest) (*storagePb.StorageReadResponse, error) {
	newErr := grpc_errors.ErrorsWithScope("StorageStorageService.Read")

	bucketHandle, err := s.getBucketByName(ctx, req.BucketName)
	if err != nil {
		return nil, bucketLookupError(newErr, err)
	}

	reader, err := bucketHandle.Object(req.Key).NewReader(ctx)
	if err != nil {
		if isPermissionDenied(err) {
			return nil, newErr(
				codes.PermissionDenied,
				"unable to read file, have you requested access to this bucket?",
				err,
			)
		}

		return nil, newErr(
			codes.Internal,
			"unable to ger reader for object",
			err,
		)
	}
	defer reader.Close()

	bytes, err := io.ReadAll(reader)
	if err != nil {
		if isPermissionDenied(err) {
			return nil, newErr(
				codes.PermissionDenied,
				"unable to read file, have you requested access to this bucket?",
				err,
			)
		}

		return nil, newErr(
			codes.Internal,
			"error reading object stream",
			err,
		)
	}

	return &storagePb.StorageReadResponse{
		Body: bytes,
	}, nil
}

/**
 * Stores a new Item in a Google Cloud Storage Bucket
 */
func (s *StorageStorageService) Write(ctx context.Context, req *storagePb.StorageWriteRequest) (*storagePb.StorageWriteResponse, error) {
	newErr := grpc_errors.ErrorsWithScope("StorageStorageService.Write")

	bucketHandle, err := s.getBucketByName(ctx, req.BucketName)
	if err != nil {
		return nil, bucketLookupError(newErr, err)
	}

	writer := bucketHandle.Object(req.Key).NewWriter(ctx)
	writer.ObjectAttrs().ContentType = content.DetectContentType(req.Key, req.Body)

	if _, err := writer.Write(req.Body); err != nil {
		if isPermissionDenied(err) {
			return nil, newErr(
				codes.PermissionDenied,
				"unable to write to file, have you requested access to this bucket?",
				err,
			)
		}

		return nil, newErr(
			codes.Internal,
			"unable to write object",
			err,
		)
	}

	if err := writer.Close(); err != nil {
		if isPermissionDenied(err) {
			return nil, newErr(
				codes.PermissionDenied,
				"unable to write to file, have you requested access to this bucket?",
				err,
			)
		}

		return nil, newErr(
			codes.Internal,
			"error closing object write",
			err,
		)
	}

	return &storagePb.StorageWriteResponse{}, nil
}

/**
 * Delete an Item in a Google Cloud Storage Bucket
 */
func (s *StorageStorageService) Delete(ctx context.Context, req *storagePb.StorageDeleteRequest) (*storagePb.StorageDeleteResponse, error) {
	newErr := grpc_errors.ErrorsWithScope("StorageStorageService.Delete")

	bucketHandle, err := s.getBucketByName(ctx, req.BucketName)
	if err != nil {
		return nil, bucketLookupError(newErr, err)
	}

	if err := bucketHandle.Object(req.Key).Delete(ctx); err != nil {
		if isPermissionDenied(err) {
			return nil, newErr(
				codes.PermissionDenied,
				"unable to delete to file, have you requested access to this bucket?",
				err,
			)
		}

		// ignore errors caused by the Object not existing.
		// This is to unify delete behavior between providers.
		if !errors.Is(err, storage.ErrObjectNotExist) {
			return nil, newErr(
				codes.NotFound,
				"object does not exist",
				err,
			)
		}
	}

	return &storagePb.StorageDeleteResponse{}, nil
}

func (s *StorageStorageService) PreSignUrl(ctx context.Context, req *storagePb.StoragePreSignUrlRequest) (*storagePb.StoragePreSignUrlResponse, error) {
	newErr := grpc_errors.ErrorsWithScope("StorageStorageService.PreSignedUrl")

	bucketHandle, err := s.getBucketByName(ctx, req.BucketName)
	if err != nil {
		return nil, bucketLookupError(newErr, err)
	}

	method := "GET"
	if req.Operation == storagePb.StoragePreSignUrlRequest_WRITE {
		method = "PUT"
	}

	opts := &storage.SignedURLOptions{
		Scheme:  storage.SigningSchemeV4,
		Method:  method,
		Expires: time.Now().Add(req.Expiry.AsDuration()),
	}

	signedUrl, err := bucketHandle.SignedURL(req.Key, opts)
	if err != nil {
		return nil, newErr(
			codes.Internal,
			"failed to create signed url",
			err,
		)
	}

	return &storagePb.StoragePreSignUrlResponse{
		Url: signedUrl,
	}, nil
}

func (s *StorageStorageService) ListBlobs(ctx context.Context, req *storagePb.StorageListBlobsRequest) (*storagePb.StorageListBlobsResponse, error) {
	newErr := grpc_errors.ErrorsWithScope("StorageStorageService.ListFiles")

	bucketHandle, err := s.getBucketByName(ctx, req.BucketName)
	if err != nil {
		return nil, bucketLookupError(newErr, err)
	}

	iter := bucketHandle.Objects(ctx, &storage.Query{
		Projection: storage.ProjectionNoACL,
		Prefix:     req.Prefix,
	})

	fis := make([]*storagePb.Blob, 0)
	for {
		obj, err := iter.Next()

		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, newErr(codes.Internal, "error occurred iterating objects", err)
		}

		fis = append(fis, &storagePb.Blob{
			Key: obj.Name,
		})
	}

	return &storagePb.StorageListBlobsResponse{
		Blobs: fis,
	}, nil
}

func (s *StorageStorageService) Exists(ctx context.Context, req *storagePb.StorageExistsRequest) (*storagePb.StorageExistsResponse, error) {
	newErr := grpc_errors.ErrorsWithScope("StorageStorageService.Exists")

	bucketHandle, err := s.getBucketByName(ctx, req.BucketName)
	if err != nil {
		return nil, bucketLookupError(newErr, err)
	}

	_, err = bucketHandle.Object(req.Key).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return &storagePb.StorageExistsResponse{
			Exists: false,
		}, nil
	}
	if err != nil {
		return nil, newErr(codes.Internal, "error calling object.Attrs", err)
	}

	return &storagePb.StorageExistsResponse{
		Exists: true,
	}, nil
}

/**
 * Creates a new Storage Plugin for use in GCP
 */
func New() (*StorageStorageService, error) {
	ctx := context.Background()

	credentials, credentialsError := google.FindDefaultCredentials(ctx,
		storage.ScopeReadWrite,
		// required for signing blob urls
		iamcredentials.CloudPlatformScope,
	)
	if credentialsError != nil {
		return nil, fmt.Errorf("GCP credentials error: %w", credentialsError)
	}

	// Get the client credentials
	client, err := storage.NewClient(ctx, option.WithCredentials(credentials))
	if err != nil {
		return nil, fmt.Errorf("storage client error: %w", err)
	}

	return newStorageService(ifaces_gcloud_storage.AdaptStorageClient(client), credentials.ProjectID), nil
}

func NewWithClient(client ifaces_gcloud_storage.StorageClient) (*StorageStorageService, error) {
	return newStorageService(client, ""), nil
}
