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
	"net/http"
	"os"
	"sync"

	"cloud.google.com/go/storage"
	"github.com/golang/mock/gomock"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"golang.org/x/time/rate"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	storage_mock "github.com/nitrictech/nitric/cloud/gcp/mocks/gcp_storage"
	storagePb "github.com/nitrictech/nitric/core/pkg/proto/storage/v1"
)

func bucketAttrs(gcsName, nitricName, resourceType string) *storage.BucketAttrs {
	return &storage.BucketAttrs{
		Name: gcsName,
		Labels: map[string]string{
			"x-nitric-test-stack-name": nitricName,
			"x-nitric-test-stack-type": resourceType,
		},
	}
}

// expectListing makes the next call to client.Buckets return the given results in order.
func expectListing(ctrl *gomock.Controller, client *storage_mock.MockStorageClient, results ...func(*storage_mock.MockBucketIterator) *gomock.Call) *gomock.Call {
	it := storage_mock.NewMockBucketIterator(ctrl)
	calls := make([]*gomock.Call, 0, len(results))
	for _, result := range results {
		calls = append(calls, result(it))
	}
	gomock.InOrder(calls...)
	return client.EXPECT().Buckets(gomock.Any(), gomock.Any()).Return(it)
}

func yields(attrs *storage.BucketAttrs) func(*storage_mock.MockBucketIterator) *gomock.Call {
	return func(it *storage_mock.MockBucketIterator) *gomock.Call { return it.EXPECT().Next().Return(attrs, nil) }
}

func fails(err error) func(*storage_mock.MockBucketIterator) *gomock.Call {
	return func(it *storage_mock.MockBucketIterator) *gomock.Call { return it.EXPECT().Next().Return(nil, err) }
}

var done = fails(iterator.Done)

var _ = Describe("bucket cache", func() {
	os.Setenv("NITRIC_STACK_ID", "test-stack")

	var (
		ctrl   *gomock.Controller
		client *storage_mock.MockStorageClient
		svc    *StorageStorageService
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		client = storage_mock.NewMockStorageClient(ctrl)
		svc = newStorageService(client, "")
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	allowEveryRefresh := func() {
		svc.refreshLimiter = rate.NewLimiter(rate.Inf, 1)
	}

	It("ignores buckets the stack labeled as another resource type", func() {
		expectListing(ctrl, client, yields(bucketAttrs("website-1234", "files", "website")), done)

		_, err := svc.getBucketByName(context.Background(), "files")
		Expect(errors.Is(err, errBucketNotFound)).To(BeTrue())
	})

	It("keeps no partial cache when a listing fails, and retries on the next call", func() {
		allowEveryRefresh()
		expectListing(ctrl, client, yields(bucketAttrs("first-1234", "first", "bucket")), fails(errors.New("transient")))
		expectListing(ctrl, client, yields(bucketAttrs("first-1234", "first", "bucket")), yields(bucketAttrs("second-1234", "second", "bucket")), done)
		client.EXPECT().Bucket("first-1234").Return(storage_mock.NewMockBucketHandle(ctrl)).Times(2)
		second := storage_mock.NewMockBucketHandle(ctrl)
		client.EXPECT().Bucket("second-1234").Return(second)

		_, err := svc.getBucketByName(context.Background(), "first")
		Expect(err).To(MatchError(ContainSubstring("transient")))
		Expect(svc.buckets).To(BeNil())

		bucket, err := svc.getBucketByName(context.Background(), "second")
		Expect(err).NotTo(HaveOccurred())
		Expect(bucket).To(BeIdenticalTo(second))
	})

	It("does not list again within the refresh interval after a failure", func() {
		expectListing(ctrl, client, fails(errors.New("quota exceeded")))

		_, firstErr := svc.getBucketByName(context.Background(), "files")
		_, secondErr := svc.getBucketByName(context.Background(), "files")

		Expect(firstErr).To(MatchError(ContainSubstring("quota exceeded")))
		Expect(secondErr).To(MatchError(ContainSubstring("quota exceeded")))
	})

	It("lists again on a cache miss, finding buckets labeled after the first listing", func() {
		allowEveryRefresh()
		expectListing(ctrl, client, done)
		expectListing(ctrl, client, yields(bucketAttrs("late-1234", "late", "bucket")), done)
		late := storage_mock.NewMockBucketHandle(ctrl)
		client.EXPECT().Bucket("late-1234").Return(late)

		_, err := svc.getBucketByName(context.Background(), "late")
		Expect(errors.Is(err, errBucketNotFound)).To(BeTrue())

		bucket, err := svc.getBucketByName(context.Background(), "late")
		Expect(err).NotTo(HaveOccurred())
		Expect(bucket).To(BeIdenticalTo(late))
	})

	It("shares one listing between concurrent callers", func() {
		release := make(chan struct{})
		it := storage_mock.NewMockBucketIterator(ctrl)
		gomock.InOrder(
			it.EXPECT().Next().DoAndReturn(func() (*storage.BucketAttrs, error) {
				<-release
				return bucketAttrs("files-1234", "files", "bucket"), nil
			}),
			it.EXPECT().Next().Return(nil, iterator.Done),
		)
		client.EXPECT().Buckets(gomock.Any(), gomock.Any()).Return(it).Times(1)
		client.EXPECT().Bucket("files-1234").Return(storage_mock.NewMockBucketHandle(ctrl))

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := svc.getBucketByName(context.Background(), "files")
				errs <- err
			}()
		}
		close(release)
		wg.Wait()
		close(errs)

		for err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("returns when the caller's context is cancelled while a listing is in flight", func() {
		listingStarted := make(chan struct{})
		release := make(chan struct{})
		it := storage_mock.NewMockBucketIterator(ctrl)
		it.EXPECT().Next().DoAndReturn(func() (*storage.BucketAttrs, error) {
			close(listingStarted)
			<-release
			return nil, iterator.Done
		})
		client.EXPECT().Buckets(gomock.Any(), gomock.Any()).Return(it)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-listingStarted
			cancel()
		}()

		_, err := svc.getBucketByName(ctx, "files")
		Expect(err).To(MatchError(context.Canceled))

		By("letting the shared listing finish despite the cancellation")
		close(release)
		Eventually(func() map[string]any {
			svc.bucketsMu.RLock()
			defer svc.bucketsMu.RUnlock()
			if svc.buckets == nil {
				return nil
			}
			return map[string]any{}
		}).ShouldNot(BeNil())
	})

	for _, tc := range []struct {
		name    string
		listErr error
		want    codes.Code
	}{
		{"permission denied", &googleapi.Error{Code: http.StatusForbidden}, codes.PermissionDenied},
		{"other listing failure", errors.New("connection reset"), codes.Unavailable},
	} {
		It("maps a "+tc.name+" while listing buckets to "+tc.want.String(), func() {
			expectListing(ctrl, client, fails(tc.listErr))

			_, err := svc.Exists(context.Background(), &storagePb.StorageExistsRequest{BucketName: "files", Key: "key"})
			Expect(status.Code(err)).To(Equal(tc.want))
		})
	}

	It("reports a bucket missing from a successful listing as NotFound", func() {
		expectListing(ctrl, client, done)

		_, err := svc.Exists(context.Background(), &storagePb.StorageExistsRequest{BucketName: "files", Key: "key"})
		Expect(status.Code(err)).To(Equal(codes.NotFound))
	})
})
