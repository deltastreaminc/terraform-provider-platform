package schemamigration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func rdsAuroraServerlessCleanupSchemaRestoredAuroraClusterAndSnapshot(cfg aws.Config, vars map[string]string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	return rdsAuroraServerlessCleanupClusterAndSnapshot(ctx, rds.NewFromConfig(cfg), vars)
}

func rdsAuroraServerlessMigrationCleanupRequired(ctx context.Context, rdsClient *rds.Client, clusterID, snapshotID string) (bool, error) {
	cleanupRequired := false
	_, err := rdsClient.DescribeDBClusters(ctx, &rds.DescribeDBClustersInput{
		DBClusterIdentifier: aws.String(clusterID),
	})
	if err != nil {
		var notFound *types.DBClusterNotFoundFault
		if !errors.As(err, &notFound) {
			return false, fmt.Errorf("failed to check Aurora cluster: %w", err)
		}
		tflog.Debug(ctx, "Prior Aurora cluster does not exist, proceeding with migration test")
	} else {
		cleanupRequired = true
	}

	_, err = rdsClient.DescribeDBClusterSnapshots(ctx, &rds.DescribeDBClusterSnapshotsInput{
		DBClusterSnapshotIdentifier: aws.String(snapshotID),
	})
	if err != nil {
		var notFound *types.DBClusterSnapshotNotFoundFault
		if !errors.As(err, &notFound) {
			return false, fmt.Errorf("failed to check Aurora cluster snapshot: %w", err)
		}
		tflog.Debug(ctx, "Prior Aurora cluster snapshot does not exist, proceeding with migration test")
	} else {
		cleanupRequired = true
	}
	return cleanupRequired, nil
}

// rdsAuroraServerlessTestInstanceID returns the deterministic identifier of the writer instance that
// must be created inside a restored Aurora cluster, since restoring a cluster snapshot
// only creates the cluster shell without any instances.
func rdsAuroraServerlessTestInstanceID(clusterID string) string {
	return clusterID + "-0"
}

// rdsAuroraServerlessDescribeDBCluster returns the DB cluster matching clusterID, or an error if it does not exist.
func rdsAuroraServerlessDescribeDBCluster(ctx context.Context, rdsClient *rds.Client, clusterID string) (*types.DBCluster, error) {
	out, err := rdsClient.DescribeDBClusters(ctx, &rds.DescribeDBClustersInput{
		DBClusterIdentifier: aws.String(clusterID),
	})
	if err != nil {
		return nil, err
	}
	if len(out.DBClusters) == 0 {
		return nil, fmt.Errorf("DB cluster %s not found", clusterID)
	}
	return &out.DBClusters[0], nil
}

func rdsAuroraServerlessResolveClusterID(ctx context.Context, rdsClient *rds.Client, clusterID string) (string, error) {
	_, err := rdsAuroraServerlessDescribeDBCluster(ctx, rdsClient, clusterID)
	if err == nil {
		return clusterID, nil
	}

	var notFound *types.DBClusterNotFoundFault
	if !errors.As(err, &notFound) {
		return "", fmt.Errorf("failed to describe Aurora cluster %s: %w", clusterID, err)
	}

	result, err := rdsClient.DescribeGlobalClusters(ctx, &rds.DescribeGlobalClustersInput{
		GlobalClusterIdentifier: aws.String(clusterID),
	})
	if err != nil {
		return "", fmt.Errorf("failed to describe Aurora global cluster %s: %w", clusterID, err)
	}

	for _, globalCluster := range result.GlobalClusters {
		for _, member := range globalCluster.GlobalClusterMembers {
			if !aws.ToBool(member.IsWriter) {
				continue
			}

			clusterARN, err := arn.Parse(aws.ToString(member.DBClusterArn))
			if err != nil {
				return "", fmt.Errorf("failed to parse writer cluster ARN: %w", err)
			}
			if clusterARN.Region != rdsClient.Options().Region {
				return "", fmt.Errorf("Aurora global writer is in region %s, expected %s", clusterARN.Region, rdsClient.Options().Region)
			}

			resourceType, writerClusterID, ok := strings.Cut(clusterARN.Resource, ":")
			if !ok || resourceType != "cluster" || writerClusterID == "" {
				return "", fmt.Errorf("invalid Aurora writer cluster ARN: %s", aws.ToString(member.DBClusterArn))
			}
			return writerClusterID, nil
		}
	}

	return "", fmt.Errorf("writer cluster not found for Aurora global cluster %s", clusterID)
}

// rdsAuroraServerlessPrepareClusterForMigration mirrors PrepareRDSForMigration for an Aurora DB cluster:
// it snapshots the main cluster, restores it into a test cluster with a single writer
// instance, and enables an AWS-managed master password on the restored cluster.
func rdsAuroraServerlessPrepareClusterForMigration(ctx context.Context, rdsClient *rds.Client, mainClusterIdentifier, apiServerVersion, infraID string) (restoredClusterID, restoredEndpoint, restoredMasterSecretName, snapshotID string, err error) {
	resolvedClusterID, err := rdsAuroraServerlessResolveClusterID(ctx, rdsClient, mainClusterIdentifier)
	if err != nil {
		return "", "", "", "", err
	}

	tflog.Debug(ctx, "Resolved Aurora source cluster", map[string]interface{}{
		"original_cluster_id": mainClusterIdentifier,
		"resolved_cluster_id": resolvedClusterID,
	})
	mainClusterIdentifier = resolvedClusterID

	snapshotID, err = rdsAuroraServerlessCreateClusterSnapshot(ctx, rdsClient, mainClusterIdentifier, apiServerVersion, infraID)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to create Aurora cluster snapshot: %v", err)
	}

	restoredClusterID, err = rdsAuroraServerlessCreateTestCluster(ctx, rdsClient, snapshotID, apiServerVersion, mainClusterIdentifier, infraID)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to create test Aurora cluster: %v", err)
	}

	mainCluster, err := rdsAuroraServerlessDescribeDBCluster(ctx, rdsClient, mainClusterIdentifier)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to get main cluster details for KMS key: %v", err)
	}
	if mainCluster.KmsKeyId == nil {
		return "", "", "", "", fmt.Errorf("main Aurora cluster %s does not have a KMS key", mainClusterIdentifier)
	}

	if err = rdsAuroraServerlessEnableManagedPasswordForCluster(ctx, rdsClient, restoredClusterID, *mainCluster.KmsKeyId); err != nil {
		return "", "", "", "", fmt.Errorf("failed to enable managed password: %v", err)
	}

	_, restoredMasterSecretName, err = rdsAuroraServerlessWaitForClusterRDSSecret(ctx, rdsClient, restoredClusterID)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to wait for RDS secret: %v", err)
	}

	restoredCluster, err := rdsAuroraServerlessDescribeDBCluster(ctx, rdsClient, restoredClusterID)
	if err != nil {
		return "", "", "", "", fmt.Errorf("failed to get restored cluster details: %v", err)
	}
	if restoredCluster.Endpoint == nil {
		return "", "", "", "", fmt.Errorf("restored Aurora cluster %s has no endpoint", restoredClusterID)
	}
	restoredEndpoint = *restoredCluster.Endpoint

	tflog.Debug(ctx, "Aurora cluster migration preparation completed", map[string]interface{}{
		"restored_cluster_id":     restoredClusterID,
		"restored_endpoint":       restoredEndpoint,
		"restored_master_secret":  restoredMasterSecretName,
		"snapshot_id":             snapshotID,
		"main_cluster_identifier": mainClusterIdentifier,
	})

	return restoredClusterID, restoredEndpoint, restoredMasterSecretName, snapshotID, nil
}

// rdsAuroraServerlessCreateClusterSnapshot creates a DB cluster snapshot of the main Aurora cluster and returns its ID.
func rdsAuroraServerlessCreateClusterSnapshot(ctx context.Context, rdsClient *rds.Client, mainClusterIdentifier, apiServerVersion, infraID string) (string, error) {
	snapshotID := generateSnapshotID(infraID, apiServerVersion)

	_, err := rdsClient.CreateDBClusterSnapshot(ctx, &rds.CreateDBClusterSnapshotInput{
		DBClusterIdentifier:         aws.String(mainClusterIdentifier),
		DBClusterSnapshotIdentifier: aws.String(snapshotID),
		Tags: []types.Tag{
			{
				Key:   aws.String("deltastream-schema-check"),
				Value: aws.String(fmt.Sprintf("ds-%s", infraID)),
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create Aurora cluster snapshot %s: %v", snapshotID, err)
	}

	waiter := rds.NewDBClusterSnapshotAvailableWaiter(rdsClient)
	if err := waiter.Wait(ctx, &rds.DescribeDBClusterSnapshotsInput{
		DBClusterSnapshotIdentifier: aws.String(snapshotID),
	}, 30*time.Minute); err != nil {
		return "", fmt.Errorf("failed waiting for Aurora cluster snapshot %s: %v", snapshotID, err)
	}

	tflog.Debug(ctx, "Aurora cluster snapshot created", map[string]interface{}{
		"snapshot_id":    snapshotID,
		"source_cluster": mainClusterIdentifier,
	})

	return snapshotID, nil
}

// rdsAuroraServerlessCreateTestCluster restores an Aurora cluster from the given snapshot, using the same
// network and parameter group settings as the main cluster, then adds the writer instance
// that the cluster needs in order to accept connections and returns the new cluster's identifier.
func rdsAuroraServerlessCreateTestCluster(ctx context.Context, rdsClient *rds.Client, snapshotID, apiServerVersion, mainClusterIdentifier, infraID string) (string, error) {
	restoredClusterID := generateRDSInstanceID(infraID, apiServerVersion)

	mainCluster, err := rdsAuroraServerlessDescribeDBCluster(ctx, rdsClient, mainClusterIdentifier)
	if err != nil {
		return "", fmt.Errorf("failed to get main cluster details for network settings: %v", err)
	}
	if mainCluster.DBClusterParameterGroup == nil {
		return "", fmt.Errorf("main Aurora cluster %s has no DB cluster parameter group configured, cannot proceed with migration test", mainClusterIdentifier)
	}
	if mainCluster.ServerlessV2ScalingConfiguration == nil {
		return "", fmt.Errorf("main Aurora cluster %s has no Serverless V2 scaling configuration", mainClusterIdentifier)
	}

	securityGroupIDs := make([]string, len(mainCluster.VpcSecurityGroups))
	for i, sg := range mainCluster.VpcSecurityGroups {
		securityGroupIDs[i] = *sg.VpcSecurityGroupId
	}

	tags := []types.Tag{
		{Key: aws.String("Purpose"), Value: aws.String("schema-migration-test")},
		{Key: aws.String("DoNotUse"), Value: aws.String("true")},
		{Key: aws.String("deltastream-schema-check"), Value: aws.String(fmt.Sprintf("ds-%s", infraID))},
	}

	_, err = rdsClient.RestoreDBClusterFromSnapshot(ctx, &rds.RestoreDBClusterFromSnapshotInput{
		DBClusterIdentifier:         aws.String(restoredClusterID),
		SnapshotIdentifier:          aws.String(snapshotID),
		Engine:                      mainCluster.Engine,
		EngineVersion:               mainCluster.EngineVersion,
		EngineMode:                  aws.String("provisioned"),
		DBSubnetGroupName:           mainCluster.DBSubnetGroup,
		VpcSecurityGroupIds:         securityGroupIDs,
		DBClusterParameterGroupName: mainCluster.DBClusterParameterGroup,
		ServerlessV2ScalingConfiguration: &types.ServerlessV2ScalingConfiguration{
			MinCapacity: mainCluster.ServerlessV2ScalingConfiguration.MinCapacity,
			MaxCapacity: mainCluster.ServerlessV2ScalingConfiguration.MaxCapacity,
		},
		DeletionProtection: aws.Bool(false),
		CopyTagsToSnapshot: aws.Bool(false),
		Tags:               tags,
	})
	if err != nil {
		return "", fmt.Errorf("failed to restore Aurora cluster from snapshot: %v", err)
	}

	clusterWaiter := rds.NewDBClusterAvailableWaiter(rdsClient)
	if err := clusterWaiter.Wait(ctx, &rds.DescribeDBClustersInput{
		DBClusterIdentifier: aws.String(restoredClusterID),
	}, 30*time.Minute); err != nil {
		return "", fmt.Errorf("failed waiting for restored Aurora cluster: %v", err)
	}

	// Restoring a cluster snapshot only creates the cluster shell; Aurora requires at least
	// one DB instance before it can accept connections.
	instanceID := rdsAuroraServerlessTestInstanceID(restoredClusterID)
	_, err = rdsClient.CreateDBInstance(ctx, &rds.CreateDBInstanceInput{
		DBInstanceIdentifier: aws.String(instanceID),
		DBClusterIdentifier:  aws.String(restoredClusterID),
		Engine:               mainCluster.Engine,
		DBInstanceClass:      aws.String("db.serverless"),
		PubliclyAccessible:   aws.Bool(false),
		Tags:                 tags,
	})
	if err != nil {
		return "", fmt.Errorf("failed to create writer instance for restored Aurora cluster: %v", err)
	}

	instanceWaiter := rds.NewDBInstanceAvailableWaiter(rdsClient)
	if err := instanceWaiter.Wait(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(instanceID),
	}, 30*time.Minute); err != nil {
		return "", fmt.Errorf("failed waiting for restored Aurora cluster writer instance: %v", err)
	}

	return restoredClusterID, nil
}

// rdsAuroraServerlessEnableManagedPasswordForCluster is the cluster-level equivalent of enableManagedPassword.
func rdsAuroraServerlessEnableManagedPasswordForCluster(ctx context.Context, rdsClient *rds.Client, restoredClusterID string, kmsKeyID string) error {
	_, err := rdsClient.ModifyDBCluster(ctx, &rds.ModifyDBClusterInput{
		DBClusterIdentifier:      aws.String(restoredClusterID),
		ManageMasterUserPassword: aws.Bool(true),
		MasterUserSecretKmsKeyId: aws.String(kmsKeyID),
		ApplyImmediately:         aws.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("failed to enable managed password for cluster %s: %v", restoredClusterID, err)
	}
	return nil
}

// rdsAuroraServerlessWaitForClusterRDSSecret is the cluster-level equivalent of waitForRDSSecret.
func rdsAuroraServerlessWaitForClusterRDSSecret(ctx context.Context, rdsClient *rds.Client, restoredClusterID string) (secretArn, secretName string, err error) {
	var foundSecretArn string
	for i := 0; i < 30; i++ {
		cluster, descErr := rdsAuroraServerlessDescribeDBCluster(ctx, rdsClient, restoredClusterID)
		if descErr == nil && cluster.MasterUserSecret != nil &&
			cluster.MasterUserSecret.SecretArn != nil &&
			aws.ToString(cluster.MasterUserSecret.SecretStatus) == "active" {
			foundSecretArn = *cluster.MasterUserSecret.SecretArn
			break
		}
		time.Sleep(10 * time.Second)
	}
	if foundSecretArn == "" {
		return "", "", fmt.Errorf("failed to get RDS secret ARN after 5 minutes for cluster %s", restoredClusterID)
	}

	parts := strings.Split(foundSecretArn, ":")
	restoredMasterSecretName := parts[len(parts)-1]
	if idx := strings.LastIndex(restoredMasterSecretName, "-"); idx != -1 {
		restoredMasterSecretName = restoredMasterSecretName[:idx]
	}

	secretArn = foundSecretArn
	secretName = restoredMasterSecretName

	tflog.Debug(ctx, "rdsAuroraServerlessWaitForClusterRDSSecret finished", map[string]interface{}{
		"secret_arn":  secretArn,
		"secret_name": secretName,
	})

	return
}

// rdsAuroraServerlessCleanupClusterAndSnapshot deletes the test Aurora cluster's writer instance, the
// cluster itself, and the cluster snapshot created for schema migration testing.
func rdsAuroraServerlessCleanupClusterAndSnapshot(ctx context.Context, rdsClient *rds.Client, templateVarsForSchemaMigrationTest map[string]string) error {
	clusterID := templateVarsForSchemaMigrationTest["test_rds_instance_id"]
	if clusterID != "" {
		instanceID := rdsAuroraServerlessTestInstanceID(clusterID)
		_, err := rdsClient.DeleteDBInstance(ctx, &rds.DeleteDBInstanceInput{
			DBInstanceIdentifier: aws.String(instanceID),
			SkipFinalSnapshot:    aws.Bool(true),
		})
		if err != nil {
			var notFound *types.DBInstanceNotFoundFault
			if !errors.As(err, &notFound) {
				return fmt.Errorf("failed to delete Aurora cluster instance: id: %s, %w", instanceID, err)
			}
			tflog.Debug(ctx, "Aurora cluster instance not found, skipping deletion")
		} else {
			// DeleteDBCluster requires the cluster to have no instances, so wait for the
			// writer instance delete to finish before attempting it.
			instanceWaiter := rds.NewDBInstanceDeletedWaiter(rdsClient)
			if err := instanceWaiter.Wait(ctx, &rds.DescribeDBInstancesInput{
				DBInstanceIdentifier: aws.String(instanceID),
			}, 10*time.Minute); err != nil {
				return fmt.Errorf("failed waiting for Aurora cluster instance deletion: id: %s, %w", instanceID, err)
			}
		}

		_, err = rdsClient.DeleteDBCluster(ctx, &rds.DeleteDBClusterInput{
			DBClusterIdentifier: aws.String(clusterID),
			SkipFinalSnapshot:   aws.Bool(true),
		})
		if err != nil {
			var notFound *types.DBClusterNotFoundFault
			if !errors.As(err, &notFound) {
				return fmt.Errorf("failed to delete Aurora cluster: id: %s, %w", clusterID, err)
			}
			tflog.Debug(ctx, "Aurora cluster not found, skipping deletion")
		}
	}

	snapshotID := templateVarsForSchemaMigrationTest["snapshot_id"]
	if snapshotID == "" {
		snapshotID = generateSnapshotID(templateVarsForSchemaMigrationTest["infraID"], templateVarsForSchemaMigrationTest["ApiServerNewVersion"])
	}
	_, err := rdsClient.DeleteDBClusterSnapshot(ctx, &rds.DeleteDBClusterSnapshotInput{
		DBClusterSnapshotIdentifier: aws.String(snapshotID),
	})
	if err != nil {
		var notFound *types.DBClusterSnapshotNotFoundFault
		if !errors.As(err, &notFound) {
			return fmt.Errorf("failed to delete Aurora cluster snapshot: id: %s, %w", snapshotID, err)
		}
		tflog.Debug(ctx, "Aurora cluster snapshot not found, skipping deletion")
	}

	tflog.Debug(ctx, "Successfully cleaned up schema migration test Aurora cluster and snapshot", map[string]interface{}{
		"cluster_id":  clusterID,
		"snapshot_id": snapshotID,
	})
	return nil
}
