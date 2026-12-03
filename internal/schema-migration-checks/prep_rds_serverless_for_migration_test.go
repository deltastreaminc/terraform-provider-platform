package schemamigration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds"
)

func TestCreateTestAuroraClusterScalingConfiguration(t *testing.T) {
	for _, test := range []struct {
		name          string
		scalingConfig string
		wantError     string
		wantRestore   bool
	}{
		{
			name:      "missing scaling configuration",
			wantError: "has no Serverless V2 scaling configuration",
		},
		{
			name:          "copies scaling configuration",
			scalingConfig: "<ServerlessV2ScalingConfiguration><MinCapacity>0.5</MinCapacity><MaxCapacity>4</MaxCapacity></ServerlessV2ScalingConfiguration>",
			wantError:     "failed to restore Aurora cluster from snapshot",
			wantRestore:   true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			restoreRequests := make(chan [2]string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if err := request.ParseForm(); err != nil {
					t.Errorf("parse request: %v", err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				writer.Header().Set("Content-Type", "text/xml")
				switch request.Form.Get("Action") {
				case "DescribeDBClusters":
					fmt.Fprintf(writer, "<DescribeDBClustersResponse><DescribeDBClustersResult><DBClusters><DBCluster><Engine>aurora-postgresql</Engine><DBClusterParameterGroup>test-group</DBClusterParameterGroup>%s</DBCluster></DBClusters></DescribeDBClustersResult></DescribeDBClustersResponse>", test.scalingConfig)
				case "RestoreDBClusterFromSnapshot":
					restoreRequests <- [2]string{request.Form.Get("ServerlessV2ScalingConfiguration.MinCapacity"), request.Form.Get("ServerlessV2ScalingConfiguration.MaxCapacity")}
					writer.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(writer, "<ErrorResponse><Error><Code>TestStop</Code><Message>stop after restore request</Message></Error></ErrorResponse>")
				default:
					t.Errorf("unexpected RDS action %q", request.Form.Get("Action"))
					writer.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			cfg := aws.Config{
				Region: "us-east-1",
				Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
					return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
				}),
				RetryMaxAttempts: 1,
			}
			client := rds.NewFromConfig(cfg, func(options *rds.Options) {
				options.BaseEndpoint = aws.String(server.URL)
			})
			_, err := createTestAuroraCluster(context.Background(), client, "snapshot", "1.0", "main-cluster", "test")
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("got error %v, want %q", err, test.wantError)
			}
			select {
			case capacities := <-restoreRequests:
				if !test.wantRestore || capacities != [2]string{"0.5", "4"} {
					t.Errorf("unexpected restore capacities: %v", capacities)
				}
			default:
				if test.wantRestore {
					t.Error("expected a restore request")
				}
			}
		})
	}
}

func TestWaitForClusterRDSSecretReady(t *testing.T) {
	responses := []string{
		"<SecretStatus>active</SecretStatus>",
		"<SecretArn>arn:aws:secretsmanager:us-east-1:123456789012:secret:test-secret-ABC123</SecretArn><SecretStatus>creating</SecretStatus>",
		"<SecretArn>arn:aws:secretsmanager:us-east-1:123456789012:secret:test-secret-ABC123</SecretArn><SecretStatus>active</SecretStatus>",
	}
	requests := make(chan string, len(responses))
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := request.ParseForm(); err != nil {
			t.Errorf("parse request: %v", err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Form.Get("Action") != "DescribeDBClusters" || len(responses) == 0 {
			t.Errorf("unexpected RDS request: %v", request.Form)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		response := responses[0]
		responses = responses[1:]
		requests <- response
		writer.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(writer, "<DescribeDBClustersResponse><DescribeDBClustersResult><DBClusters><DBCluster><MasterUserSecret>%s</MasterUserSecret></DBCluster></DBClusters></DescribeDBClustersResult></DescribeDBClustersResponse>", response)
	}))
	defer server.Close()

	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
		RetryMaxAttempts: 1,
	}
	client := rds.NewFromConfig(cfg, func(options *rds.Options) {
		options.BaseEndpoint = aws.String(server.URL)
	})
	arn, name, err := waitForClusterRDSSecret(context.Background(), client, "test-cluster")
	if err != nil {
		t.Fatalf("wait for secret: %v", err)
	}
	if arn != "arn:aws:secretsmanager:us-east-1:123456789012:secret:test-secret-ABC123" || name != "test-secret" {
		t.Errorf("got ARN %q and name %q", arn, name)
	}
	if len(requests) != 3 {
		t.Errorf("got %d requests, want 3", len(requests))
	}
}
