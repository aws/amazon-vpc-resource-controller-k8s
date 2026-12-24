package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
)

func getMockEC2Wrapper() ec2Wrapper {
	return ec2Wrapper{}
}
func Test_getRegionalStsEndpoint(t *testing.T) {

	ec2Wapper := getMockEC2Wrapper()

	type args struct {
		partitionID string
		region      string
	}

	tests := []struct {
		name    string
		args    args
		want    string
		wantErr bool
	}{
		{
			name: "region doesn't exist in partition",
			args: args{
				partitionID: "aws",
				region:      "us-test-2",
			},
			want:    "https://sts.us-test-2.amazonaws.com",
			wantErr: false,
		},
		{
			name: "region and service exist in partition",
			args: args{
				partitionID: "aws",
				region:      "us-west-2",
			},
			want:    "https://sts.us-west-2.amazonaws.com",
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ec2Wapper.getRegionalStsEndpoint(tt.args.region)
			if (err != nil) != tt.wantErr {
				t.Errorf("getRegionalStsEndpoint() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("getRegionalStsEndpoint() = %v, want %v", got, tt.want)
			}
		})
	}
}

// newFakeEC2Wrapper returns a wrapper whose client talks to a fake EC2 endpoint. The endpoint fails the first
// `failures` requests with the given EC2 error code and HTTP status, then returns one network interface. The SDK
// makes a single attempt per call, so every extra request counts a retry by the wrapper itself.
func newFakeEC2Wrapper(t *testing.T, errorCode string, status int, failures int32) (*ec2Wrapper, *int32) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		if atomic.AddInt32(&requests, 1) <= failures {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<Response><Errors><Error><Code>%s</Code><Message>fake</Message></Error></Errors>`+
				`<RequestID>fake</RequestID></Response>`, errorCode)
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` +
			`<DescribeNetworkInterfacesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">` +
			`<requestId>fake</requestId><networkInterfaceSet><item>` +
			`<networkInterfaceId>eni-00000000000000001</networkInterfaceId>` +
			`</item></networkInterfaceSet></DescribeNetworkInterfacesResponse>`))
	}))
	t.Cleanup(server.Close)

	client := ec2.NewFromConfig(aws.Config{
		Region:      "us-west-2",
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 1 })
		},
	}, func(o *ec2.Options) { o.BaseEndpoint = aws.String(server.URL) })

	return &ec2Wrapper{log: logr.Discard(), userServiceClient: client}, &requests
}

// EC2 reports throttling as RequestLimitExceeded, which must be retried.
func TestDescribeNetworkInterfacesPagesWithRetry_RetriesEC2Throttling(t *testing.T) {
	wrapper, requests := newFakeEC2Wrapper(t, "RequestLimitExceeded", http.StatusServiceUnavailable, 1)

	interfaces, err := wrapper.DescribeNetworkInterfacesPagesWithRetry(&ec2.DescribeNetworkInterfacesInput{})

	assert.NoError(t, err)
	assert.Len(t, interfaces, 1)
	assert.Equal(t, int32(2), atomic.LoadInt32(requests))
}

// A throttle that outlasts every attempt returns the error after MaxRetries requests.
func TestDescribeNetworkInterfacesPagesWithRetry_GivesUpAfterMaxRetries(t *testing.T) {
	wrapper, requests := newFakeEC2Wrapper(t, "RequestLimitExceeded", http.StatusServiceUnavailable, MaxRetries)

	_, err := wrapper.DescribeNetworkInterfacesPagesWithRetry(&ec2.DescribeNetworkInterfacesInput{})

	assert.ErrorContains(t, err, "RequestLimitExceeded")
	assert.Equal(t, int32(MaxRetries), atomic.LoadInt32(requests))
}

// Errors other than throttling are returned without a retry.
func TestDescribeNetworkInterfacesPagesWithRetry_DoesNotRetryOtherErrors(t *testing.T) {
	wrapper, requests := newFakeEC2Wrapper(t, "UnauthorizedOperation", http.StatusForbidden, 1)

	_, err := wrapper.DescribeNetworkInterfacesPagesWithRetry(&ec2.DescribeNetworkInterfacesInput{})

	assert.ErrorContains(t, err, "UnauthorizedOperation")
	assert.Equal(t, int32(1), atomic.LoadInt32(requests))
}
