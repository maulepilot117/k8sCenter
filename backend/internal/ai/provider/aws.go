package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/kubecenter/kubecenter/internal/ai"
)

type stsHTTPClient struct{ client *http.Client }

func (c stsHTTPClient) Do(req *http.Request) (*http.Response, error) {
	// Smithy duplicates the literal root in RawPath. Keep the signed URL
	// unchanged on the wire and match the transport's canonical url.URL.
	if req.URL.Path == "/" && req.URL.RawPath == "/" {
		req = req.Clone(req.Context())
		req.URL.RawPath = ""
	}
	return c.client.Do(req)
}

// Both endpoints and the role are bound by CloudEndpoints. Build STS directly
// so SDK profile, node metadata and executable credential sources are never used.
func signBedrock(req *http.Request, body, key []byte, id ai.CloudIdentity, client *http.Client) error {
	var source struct {
		ID     string `json:"accessKeyId"`
		Secret string `json:"secretAccessKey"`
	}
	if client == nil || client.Transport == nil || id.Principal == "" || id.Region == "" ||
		json.Unmarshal(key, &source, json.RejectUnknownMembers(true)) != nil ||
		source.ID == "" || source.Secret == "" || strings.ContainsAny(source.ID+source.Secret, " \r\n\t") {
		return ErrAuthentication
	}
	service := sts.New(sts.Options{
		Region:       id.Region,
		BaseEndpoint: aws.String("https://sts." + id.Region + ".amazonaws.com/"),
		HTTPClient:   stsHTTPClient{client},
		Retryer:      aws.NopRetryer{},
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: source.ID, SecretAccessKey: source.Secret}, nil
		}),
	})
	role, err := service.AssumeRole(req.Context(), &sts.AssumeRoleInput{
		RoleArn: aws.String(id.Principal), RoleSessionName: aws.String("k8scenter"), DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		if api, ok := errors.AsType[smithy.APIError](err); ok {
			switch api.ErrorCode() {
			case "Throttling", "ThrottlingException":
				return ErrRateLimited
			case "AccessDenied", "AccessDeniedException", "InvalidClientTokenId", "SignatureDoesNotMatch", "ExpiredToken":
				return ErrAuthentication
			}
		}
		if response, ok := errors.AsType[*awshttp.ResponseError](err); ok {
			switch response.HTTPStatusCode() {
			case http.StatusUnauthorized, http.StatusForbidden:
				return ErrAuthentication
			case http.StatusTooManyRequests:
				return ErrRateLimited
			}
		}
		return providerError(err)
	}
	c := role.Credentials
	if c == nil {
		return ErrAuthentication
	}
	session := aws.Credentials{
		AccessKeyID: aws.ToString(c.AccessKeyId), SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken: aws.ToString(c.SessionToken), CanExpire: true, Expires: aws.ToTime(c.Expiration),
	}
	if !session.HasKeys() || session.SessionToken == "" || session.Expired() {
		return ErrAuthentication
	}
	hash := sha256.Sum256(body)
	digest := hex.EncodeToString(hash[:])
	req.Header.Set("X-Amz-Content-Sha256", digest)
	if err := v4.NewSigner().SignHTTP(req.Context(), session, req, digest, "bedrock", id.Region, time.Now()); err != nil {
		return errProvider
	}
	return nil
}
