// Package objectstore 把文件放进对象存储，用的是 S3 协议。Compose 里跑的是 SeaweedFS；AWS S3 和各家云的对象存储
// 也说同样的协议。这里只包了项目用得到的几个操作，业务代码不直接碰 SDK。
package objectstore

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ErrNotFound 表示对象、分片上传或者桶不存在。
var ErrNotFound = errors.New("对象存储里没有")

const (
	// callTimeout 是一次小操作的时限：正常只要几毫秒。
	callTimeout = 10 * time.Second
	// putTimeout 是存一个文件的时限：经过 API 上传的最大 100 MiB。
	putTimeout = 2 * time.Minute
	// cacheControl：文件名是随机的，同一个名字的内容永远不变，浏览器（和以后的 CDN）可以一直留着。
	cacheControl = "public, max-age=31536000, immutable"
)

// Config 是连接对象存储要用的东西。
type Config struct {
	Endpoint  string // 地址，比如 http://storage:8333
	Region    string // 签名里要写；自己搭的存储不看它，AWS 要写对
	Bucket    string // 桶：所有文件都在里面
	AccessKey string
	SecretKey string
}

// Store 是一个桶。可以同时被很多请求使用。
type Store struct {
	client *s3.Client
	signer *s3.PresignClient
	bucket string
}

// New 只准备好客户端，不连接。
func New(cfg Config) (*Store, error) {
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || strings.Trim(endpoint.Path, "/") != "" {
		return nil, errors.New("对象存储的地址应该像 http://storage:8333，不带路径")
	}
	if cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("对象存储要配置桶、access key 和 secret key")
	}
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(strings.TrimRight(cfg.Endpoint, "/")),
		Region:       cfg.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		// 桶名写在路径里（/桶/对象），不是写在域名前面：自己搭的存储没有给每个桶配域名。
		UsePathStyle: true,
		// 新版 SDK 默认给每个请求加一种 AWS 自己的校验和，别家的存储不一定认识；需要的地方我们自己带 Content-MD5。
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		RetryMaxAttempts:           2, // 失败再试一次；还不行就让用户稍后再试，不要让他干等
		HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: time.Second}).DialContext,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   3 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}},
	})
	return &Store{client: client, signer: s3.NewPresignClient(client), bucket: cfg.Bucket}, nil
}

// EnsureBucket 在桶不存在时建一个。几个实例同时启动、同时去建也没关系。
func (s *Store) EnsureBucket(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)})
	if err == nil {
		return nil
	}
	if !errors.Is(translate(err), ErrNotFound) {
		return fmt.Errorf("查看桶失败: %w", translate(err))
	}
	_, err = s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(s.bucket)})
	if err != nil && errorCode(err) != "BucketAlreadyOwnedByYou" && errorCode(err) != "BucketAlreadyExists" {
		return fmt.Errorf("建桶失败: %w", translate(err))
	}
	return nil
}

// Put 把 body 存成对象 key。
func (s *Store) Put(ctx context.Context, key, contentType string, body io.ReadSeeker) error {
	ctx, cancel := context.WithTimeout(ctx, putTimeout)
	defer cancel()
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), Body: body,
		ContentType: aws.String(contentType), CacheControl: aws.String(cacheControl),
	})
	if err != nil {
		return fmt.Errorf("存对象失败: %w", translate(err))
	}
	return nil
}

// Delete 删掉对象 key；本来就没有也算成功。
func (s *Store) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err = translate(err); err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("删对象失败: %w", err)
	}
	return nil
}

// Size 返回对象 key 有多少字节；没有这个对象时返回 ErrNotFound。
func (s *Store) Size(ctx context.Context, key string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return 0, fmt.Errorf("查看对象失败: %w", translate(err))
	}
	return aws.ToInt64(out.ContentLength), nil
}

// ReadStart 读对象 key 开头最多 n 个字节，不用把整个文件取回来。
func (s *Store) ReadStart(ctx context.Context, key string, n int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), Range: aws.String(fmt.Sprintf("bytes=0-%d", n-1))})
	if err != nil {
		return nil, fmt.Errorf("读对象失败: %w", translate(err))
	}
	defer out.Body.Close()
	data, err := io.ReadAll(io.LimitReader(out.Body, n))
	if err != nil {
		return nil, fmt.Errorf("读对象失败: %w", err)
	}
	return data, nil
}

// Part 是存储里已经收到的一片。Number 从 1 开始，这是 S3 的规定。
type Part struct {
	Number int
	Size   int64
	ETag   string
}

// SignedPart 是一片的上传地址。在过期之前，把内容 PUT 到 URL、带上 Content-MD5 这个头，存储就会收下，不用再带别的凭证。
type SignedPart struct {
	// URL 只有路径和参数，没有主机：页面从哪个域名打开，就传给哪个域名，再由网关转给存储。
	URL        string
	ContentMD5 string
}

// StartParts 开始一次分片上传，返回它的编号。传齐、合并以后才会出现对象 key。
func (s *Store) StartParts(ctx context.Context, key, contentType string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), ContentType: aws.String(contentType), CacheControl: aws.String(cacheControl),
	})
	if err != nil {
		return "", fmt.Errorf("开始分片上传失败: %w", translate(err))
	}
	if aws.ToString(out.UploadId) == "" {
		return "", errors.New("开始分片上传失败: 存储没有给编号")
	}
	return aws.ToString(out.UploadId), nil
}

// SignPart 给第 number 片签一个地址。签名是在本机算的，不访问存储。
//
// 签名里包含长度和内容的 MD5：多传一个字节、少带一个头、改了片号，签名就对不上；内容和 MD5 对不上，存储也不收。
// 所以拿到这个地址的人，只能用它传这一片这份内容。
func (s *Store) SignPart(ctx context.Context, key, uploadID string, number int, size int64, md5Hex string, expires time.Duration) (SignedPart, error) {
	sum, err := hex.DecodeString(md5Hex)
	if err != nil || len(sum) != 16 {
		return SignedPart{}, errors.New("MD5 必须是 32 位十六进制字符串")
	}
	contentMD5 := base64.StdEncoding.EncodeToString(sum)
	request, err := s.signer.PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: aws.String(uploadID), PartNumber: aws.Int32(int32(number)),
		ContentLength: aws.Int64(size), ContentMD5: aws.String(contentMD5),
	}, s3.WithPresignExpires(expires))
	if err != nil {
		return SignedPart{}, fmt.Errorf("签上传地址失败: %w", err)
	}
	address, err := url.Parse(request.URL)
	if err != nil {
		return SignedPart{}, fmt.Errorf("签上传地址失败: %w", err)
	}
	return SignedPart{URL: address.RequestURI(), ContentMD5: contentMD5}, nil
}

// Parts 列出这次上传已经收到的分片，按片号从小到大；这次上传不存在（已经合并或取消）时返回 ErrNotFound。
func (s *Store) Parts(ctx context.Context, key, uploadID string) ([]Part, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var parts []Part
	pages := s3.NewListPartsPaginator(s.client, &s3.ListPartsInput{Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: aws.String(uploadID)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("查看分片失败: %w", translate(err))
		}
		for _, p := range page.Parts {
			parts = append(parts, Part{Number: int(aws.ToInt32(p.PartNumber)), Size: aws.ToInt64(p.Size), ETag: aws.ToString(p.ETag)})
		}
	}
	return parts, nil
}

// CompleteParts 把 parts 按顺序合成对象 key。存储只是记下"这个文件由这几片组成"，不用把内容再抄一遍，所以很快。
// 这次上传不存在时返回 ErrNotFound：可能是刚刚已经合并过了，调用方要看对象在不在。
func (s *Store) CompleteParts(ctx context.Context, key, uploadID string, parts []Part) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	completed := make([]types.CompletedPart, 0, len(parts))
	for _, p := range parts {
		completed = append(completed, types.CompletedPart{PartNumber: aws.Int32(int32(p.Number)), ETag: aws.String(p.ETag)})
	}
	_, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	if err != nil {
		return fmt.Errorf("合并分片失败: %w", translate(err))
	}
	return nil
}

// AbortParts 取消一次分片上传，存储会删掉已经收到的分片；本来就没有也算成功。
func (s *Store) AbortParts(ctx context.Context, key, uploadID string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: aws.String(uploadID)})
	if err = translate(err); err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("取消分片上传失败: %w", err)
	}
	return nil
}

// Upload 是一次还没有合并、也没有取消的分片上传。
type Upload struct {
	Key     string
	ID      string
	Started time.Time
}

// Uploads 列出对象名以 prefix 开头的、没有结束的分片上传，最多 limit 个。
func (s *Store) Uploads(ctx context.Context, prefix string, limit int) ([]Upload, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var uploads []Upload
	input := &s3.ListMultipartUploadsInput{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix)}
	for {
		page, err := s.client.ListMultipartUploads(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("查看没有结束的分片上传失败: %w", translate(err))
		}
		for _, u := range page.Uploads {
			if len(uploads) == limit {
				return uploads, nil
			}
			uploads = append(uploads, Upload{Key: aws.ToString(u.Key), ID: aws.ToString(u.UploadId), Started: aws.ToTime(u.Initiated)})
		}
		if !aws.ToBool(page.IsTruncated) || aws.ToString(page.NextKeyMarker) == "" {
			return uploads, nil
		}
		input.KeyMarker, input.UploadIdMarker = page.NextKeyMarker, page.NextUploadIdMarker
	}
}

// errorCode 是存储返回的错误代码，比如 NoSuchKey；不是存储返回的错误（连不上、超时）时是空的。
func errorCode(err error) string {
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		return apiError.ErrorCode()
	}
	return ""
}

// translate 把"不存在"的几种说法统一成 ErrNotFound，别的错误原样返回。
func translate(err error) error {
	switch errorCode(err) {
	case "NoSuchKey", "NoSuchUpload", "NoSuchBucket", "NotFound":
		return fmt.Errorf("%w (%w)", ErrNotFound, err)
	}
	return err
}
