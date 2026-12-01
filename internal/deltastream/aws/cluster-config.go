// Copyright (c) DeltaStream, Inc.
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	awsconfig "github.com/deltastreaminc/terraform-provider-platform/internal/deltastream/aws/config"
	"github.com/deltastreaminc/terraform-provider-platform/internal/deltastream/aws/util"
)

func updateClusterConfig(ctx context.Context, cfg aws.Config, dp awsconfig.AWSDataplane, infraVersion string, execEngineVersion string) (d diag.Diagnostics) {
	kubeClient, err := util.GetKubeClient(ctx, cfg, dp)
	if err != nil {
		d.AddError("error getting kube client", err.Error())
		return
	}

	ns := &corev1.Namespace{ObjectMeta: v1.ObjectMeta{Name: "cluster-config"}}
	controllerutil.CreateOrUpdate(ctx, kubeClient.Client, ns, func() error {
		return nil
	})

	config, diags := dp.ClusterConfigurationData(ctx)
	d.Append(diags...)
	if d.HasError() {
		return
	}
	configOverrides, err := readClusterConfigOverrides(ctx, cfg, config)
	if err != nil {
		d.AddError("unable to read cluster config overrides", err.Error())
		return
	}

	cluster, err := util.DescribeKubeCluster(ctx, dp, cfg)
	if err != nil {
		d.AddError("error getting cluster", err.Error())
		return
	}

	promPushProxyUri, err := url.Parse(config.MetricsUrl.ValueString())
	if err != nil {
		d.AddError("error parsing cpPrometheusPushProxyUrl", err.Error())
		return
	}
	kafkaBrokers := []string{}
	diags.Append(config.KafkaHosts.ElementsAs(ctx, &kafkaBrokers, false)...)
	if diags.HasError() {
		return
	}
	// remove port
	for i, b := range kafkaBrokers {
		kafkaBrokers[i] = strings.Split(b, ":")[0]
	}

	kafkaListenerPorts := []string{}
	diags.Append(config.KafkaListenerPorts.ElementsAs(ctx, &kafkaListenerPorts, false)...)
	if diags.HasError() {
		return
	}

	vpcPrivateSubnets := []string{}
	d.Append(config.PrivateLinkSubnetIds.ElementsAs(ctx, &vpcPrivateSubnets, false)...)
	if d.HasError() {
		return
	}
	sort.Strings(vpcPrivateSubnets)

	clusterSubnetIds := []string{}
	d.Append(config.PrivateSubnetIds.ElementsAs(ctx, &clusterSubnetIds, false)...)
	if d.HasError() {
		return
	}
	sort.Strings(clusterSubnetIds)

	clusterPublicSubnetIDs := []string{}
	d.Append(config.PublicSubnetIds.ElementsAs(ctx, &clusterPublicSubnetIDs, false)...)
	if d.HasError() {
		return
	}
	sort.Strings(clusterPublicSubnetIDs)

	nodepoolInstanceTypes := []string{}
	d.Append(config.NodepoolInstanceTypes.ElementsAs(ctx, &nodepoolInstanceTypes, false)...)
	if d.HasError() {
		return
	}
	sort.Strings(nodepoolInstanceTypes)

	customCredentialsEnabled := "disabled"
	if !(config.CustomCredentialsRoleARN.IsNull() || config.CustomCredentialsRoleARN.IsUnknown()) {
		customCredentialsEnabled = "enabled"
	}
	clusterSubnetId1 := clusterSubnetIds[0]
	clusterSubnetId2 := clusterSubnetIds[1]
	clusterSubnetId3 := clusterSubnetId1
	if len(clusterSubnetIds) >= 3 {
		clusterSubnetId3 = clusterSubnetIds[2]
	}

	enableKoalaTracking := "false"
	if config.InfraType.ValueString() == "trial_multi_tenant" {
		enableKoalaTracking = "true"
	}

	cloudImagRegistry := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", config.AccountId.ValueString(), cfg.Region)
	deployConfigSecret := calcDeploymentConfigSecretName(config, cfg.Region)
	// use single entry for a geographic location so we can support both RDS classic or RDS Aurora geo replicated, this is needed as external secret has limit of 64K, so we have to keep this limited to region actually used by a dataplane
	rdsCACertsRegionalBundleName := fmt.Sprintf("rds-certs-%s-all-bundle-pem", strings.Split(strings.ToLower(cfg.Region), "-")[0])

	hashicorpVaultKeyName := strings.ToLower(fmt.Sprintf("deltastream/%s/ds/%s/aws/%s/vault", config.Stack.ValueString(), config.InfraId.ValueString(), cfg.Region))

	pgWireHostPort := 5432
	if !config.PgWireHostPort.IsNull() && config.PgWireHostPort.ValueInt64() > 0 {
		pgWireHostPort = int(config.PgWireHostPort.ValueInt64())
	}
	kubeApiServerEndpoint := *cluster.Endpoint

	kubeApiServerHost := strings.TrimPrefix(kubeApiServerEndpoint, "https://")
	kubeApiServerPort := "443"

	clusterConfig := corev1.Secret{ObjectMeta: v1.ObjectMeta{Name: "cluster-settings", Namespace: "cluster-config"}}
	_, err = controllerutil.CreateOrUpdate(ctx, kubeClient.Client, &clusterConfig, func() error {
		clusterConfig.Data = map[string][]byte{
			"meshID": []byte("deltastream"),
			// todo remove duplicate properties
			"stack":                 []byte(config.Stack.ValueString()),
			"environment":           []byte(config.Stack.ValueString()),
			"cloud":                 []byte("aws"),
			"region":                []byte(cfg.Region),
			"controlplaneRdsRegion": []byte(cfg.Region), // this can be overriden for fast failover when using RDS Aurora serverless geo replication
			"topology":              []byte("ds"),
			"dsEcrAccountID":        []byte(config.AccountId.ValueString()),
			"cloudImageRegistry":    []byte(cloudImagRegistry),
			"ociCloudImageRegistry": []byte(cloudImagRegistry),
			"deployConfigSecret":    []byte(deployConfigSecret),
			"rdsCACertsBundleName":  []byte(rdsCACertsRegionalBundleName),
			"execEngineVersion":     []byte(execEngineVersion),
			// todo remove duplicate properties
			"awsAccountID":                     []byte(config.AccountId.ValueString()),
			"infraAccountID":                   []byte(fmt.Sprintf("\"%s\"", config.AccountId.ValueString())),
			"infraID":                          []byte(config.InfraId.ValueString()),
			"infraName":                        []byte("ds-" + config.InfraId.ValueString()),
			"infraType":                        []byte(config.InfraType.ValueString()),
			"enableKoalaTracking":              []byte(`"` + enableKoalaTracking + `"`),
			"resourceID":                       []byte(config.EksResourceId.ValueString()),
			"clusterName":                      []byte(*cluster.Name),
			"cpuArchitecture":                  []byte(config.CpuArchitecture.ValueString()),
			"nodepoolCapacityType":             []byte(config.NodepoolCapacityType.ValueString()),
			"nodepoolInstanceTypes":            []byte(`["` + strings.Join(nodepoolInstanceTypes, `","`) + `"]`),
			"nodepoolCpuLimit":                 []byte(fmt.Sprintf("%d", config.NodepoolCpuLimit.ValueInt32())),
			"vpnMode":                          []byte(config.VpnMode.ValueString()),
			"tailscaleNamespace":               []byte("tailscale-" + config.InfraId.ValueString()),
			"vpcId":                            []byte(config.VpcId.ValueString()),
			"vpcCidr":                          []byte(config.VpcCidr.ValueString()),
			"vpcPrivateSubnetIDs":              []byte(strings.Join(vpcPrivateSubnets, ",")),
			"clusterPrivateSubnetIDs":          []byte(strings.Join(clusterSubnetIds, ",")),
			"clusterPrivateSubnetID1":          []byte(clusterSubnetId1),
			"clusterPrivateSubnetID2":          []byte(clusterSubnetId2),
			"clusterPrivateSubnetID3":          []byte(clusterSubnetId3),
			"clusterPublicSubnetIDs":           []byte(strings.Join(clusterPublicSubnetIDs, ",")),
			"discoveryRegion":                  []byte(cfg.Region),
			"apiServerURI":                     []byte(kubeApiServerEndpoint),
			"kubeApiServerHost":                []byte(kubeApiServerHost),
			"kubeApiServerPort":                []byte(kubeApiServerPort),
			"apiServerTokenIssuer":             []byte(*cluster.Identity.Oidc.Issuer),
			"loadbalancerClass":                []byte("service.k8s.aws/nlb"), //hardcode
			"autoscaleMin":                     []byte("3"),                   //hardcode
			"autoscaleMax":                     []byte("5"),                   //hardcode
			"debeziumRoleARN":                  []byte(config.DebeziumRoleArn.ValueString()),
			"externalSecretsRoleARN":           []byte(config.AwsSecretsManagerRoRoleARN.ValueString()),
			"infraOperatorRoleARN":             []byte(config.InfraManagerRoleArn.ValueString()),
			"secretBackend":                    []byte("vault"), //vault or openbao
			"vaultRoleARN":                     []byte(config.VaultRoleArn.ValueString()),
			"mviewStoreType":                   []byte(config.MaterializedViewStoreType.ValueString()),
			"mviewsRdsCredsSecretName":         []byte(config.RdsMViewsMasterPasswordSecret.ValueString()),
			"vaultInitRoleARN":                 []byte(config.VaultInitRoleArn.ValueString()),
			"hashicorpVaultKeyName":            []byte(hashicorpVaultKeyName),
			"lokiRoleARN":                      []byte(config.LokiRoleArn.ValueString()),
			"tempoRoleARN":                     []byte(config.TempoRoleArn.ValueString()),
			"thanosStoreGatewayRoleARN":        []byte(config.ThanosStoreGatewayRoleArn.ValueString()),
			"thanosStoreCompactorRoleARN":      []byte(config.ThanosStoreCompactorRoleArn.ValueString()),
			"thanosStoreBucketWebRoleARN":      []byte(config.ThanosStoreBucketRoleArn.ValueString()),
			"thanosSideCarRoleARN":             []byte(config.ThanosSidecarRoleArn.ValueString()),
			"deadmanAlertRoleARN":              []byte(config.DeadmanAlertRoleArn.ValueString()),
			"kubernetesVersion":                []byte(config.EksKubernetesVersion.ValueString()),
			"karpenterHelmVersion":             []byte(config.KarpenterHelmVersion.ValueString()),
			"ciliumHelmVersion":                []byte(config.CiliumHelmVersion.ValueString()),
			"karpenterRoleName":                []byte(config.KarpenterNodeRoleName.ValueString()),
			"karpenterIrsaARN":                 []byte(config.KarpenterIrsaRoleArn.ValueString()),
			"storeProxyRoleARN":                []byte(config.StoreProxyRoleArn.ValueString()),
			"sqlStoreProxyRoleARN":             []byte(config.SqlStoreProxyRoleArn.ValueString()),
			"agentBedrockRoleArn":              []byte(config.AiAgentRoleArn.ValueString()),
			"queryServiceRoleARN":              []byte(config.QueryServiceRoleArn.ValueString()),
			"interruptionQueueName":            []byte(config.InterruptionQueueName.ValueString()),
			"cw2lokiRoleARN":                   []byte(config.Cw2LokiRoleArn.ValueString()),
			"deltastreamCrossAccountRoleARN":   []byte(config.DsCrossAccountRoleArn.ValueString()),
			"kafkaRoleARN":                     []byte(config.KafkaRoleArn.ValueString()),
			"awsLoadBalancerControllerRoleARN": []byte(config.AwsLoadBalancerControllerRoleARN.ValueString()),
			"additionalApiServerCorsUris":      []byte(config.AdditionalApiServerCorsUris.ValueString()),
			"additionalWebConsoleCorsDomains":  []byte("na"), //hardcode
			"cpPrometheusPushProxyUrl":         []byte(config.MetricsUrl.ValueString()),
			"cpPrometheusPushProxyHost":        []byte(promPushProxyUri.Hostname()),
			"cpPrometheusPushProxyPort":        []byte(`"443"`), //hardcode
			"grafanaVpcHostname":               []byte(config.O11yHostname.ValueString()),
			"ciliumPolicyAuditMode":            []byte("false"),  //hardcode
			"ciliumPolicyEnforcementMode":      []byte("always"), //hardcode

			"grafanaIngressMode": []byte("default"), // deprecated
			"istioIngressMode":   []byte("default"), // deprecated

			"grafanaHostname":            []byte(config.O11yHostname.ValueString()),
			"o11yBucket":                 []byte(config.O11yBucket.ValueString()),
			"o11yEndpointSubnet":         []byte(config.O11ySubnetMode.ValueString()),
			"o11yTlsTermination":         []byte(config.O11yTlsMode.ValueString()),
			"o11yNlbSslCertificate":      []byte(ptr.Deref(config.O11yTlsCertificateArn.ValueStringPointer(), "")),
			"o11yEndpointSecurityGroups": []byte(ptr.Deref(config.O11yIngressSecurityGroups.ValueStringPointer(), "")),

			"apiHostname":                  []byte(config.ApiHostname.ValueString()),
			"consoleHostname":              []byte(config.ConsoleHostname.ValueString()),
			"consoleV2Hostname":            []byte(config.ConsoleHostname.ValueString()),
			"downloadsHostname":            []byte(config.DownloadsHostname.ValueString()),
			"pgwireHostname":               []byte(config.PgWireHostname.ValueString()),
			"pgwirePort":                   []byte(fmt.Sprintf("%q", fmt.Sprintf("%d", pgWireHostPort))),
			"pgwireExternalEndpoint":       []byte(fmt.Sprintf("%s:%d", config.PgWireHostname.ValueString(), pgWireHostPort)),
			"platformVersion":              []byte(config.ProductVersion.ValueString()),
			"apiEndpointSubnet":            []byte(config.ApiSubnetMode.ValueString()),
			"apiTlsTermination":            []byte(config.ApiTlsMode.ValueString()),
			"apiServerNlbCertificateArn":   []byte(ptr.Deref(config.ApiTlsCertificateArn.ValueStringPointer(), "")),
			"apiEndpointSecurityGroups":    []byte(ptr.Deref(config.ApiIngressSecurityGroups.ValueStringPointer(), "")),
			"pgwireEndpointSecurityGroups": []byte(ptr.Deref(config.PgwireIngressSecurityGroups.ValueStringPointer(), "")),

			"grafanaPromPushProxVpcHostname": []byte(config.MetricsUrl.ValueString()),

			"o11yNodeAffinityLabelKey":   []byte("deltastream.io/is-managed-node-group"), //default same as managed node group
			"o11yNodeAffinityLabelValue": []byte("\"true\""),
			"o11yNodeTaint":              []byte("CriticalAddonsOnly"), //default taint same as used by managed node group

			"prometheusLocalTSDBRetention": []byte("5d"),    //hardcode
			"prometheusMemoryLimit":        []byte("4Gi"),   //hardcode
			"prometheusPVCStorageSize":     []byte("300Gi"), //hardcode
			"thanosQueryMemoryLimit":       []byte("2Gi"),   //hardcode
			"thanosStoreMemoryLimit":       []byte("1.2Gi"), //hardcode

			"vpcDnsIP": []byte(config.VpcDnsIP.ValueString()),

			"workloadCredsMode":               []byte(ptr.Deref(config.WorkloadCredentialsMode.ValueStringPointer(), "iamrole")),
			"dpOperatorUserAwsSecret":         []byte(ptr.Deref(config.WorkloadCredentialsSecret.ValueStringPointer(), "")),
			"imageBuildOperatorUserAwsSecret": []byte(ptr.Deref(config.ImageBuildCredentialsSecret.ValueStringPointer(), "")),
			"workloadIamRoleArn":              []byte(ptr.Deref(config.WorkloadRoleArn.ValueStringPointer(), "")),
			"workloadManagerIamRoleArn":       []byte(ptr.Deref(config.WorkloadManagerRoleArn.ValueStringPointer(), "")),

			"customCredentialsRoleARN":            []byte(ptr.Deref(config.CustomCredentialsRoleARN.ValueStringPointer(), "")),
			"enableCustomCredentialsPlugin":       []byte(customCredentialsEnabled),
			"clickHouseBackupIamRoleArn":          []byte(ptr.Deref(config.ClickHouseBackupRoleArn.ValueStringPointer(), "")),
			"rdsCACertsSecret":                    []byte(config.RdsCACertsSecret.ValueString()),
			"rdsControlPlaneMasterPasswordSecret": []byte(config.RdsControlPlaneMasterPasswordSecret.ValueString()),
			"installationTimestamp":               []byte(config.InstallationTimestamp.ValueString()),
		}
		applyClusterConfigOverrides(clusterConfig.Data, configOverrides)
		return nil
	})
	if err != nil {
		d.AddError("error setup cluster settings", err.Error())
		return
	}

	return
}

func readClusterConfigOverrides(ctx context.Context, cfg aws.Config, config awsconfig.ClusterConfiguration) (map[string]string, error) {
	dsCfg := cfg.Copy()
	dsCfg.Region = config.DsRegion.ValueString()
	providerSecretArn := fmt.Sprintf("%s:secret:deltastream/%s/ds/aws/%s/deployment/%s/provider-orchestration", util.GetARNForCPService(ctx, cfg, config, "secretsmanager"), config.Stack.ValueString(), cfg.Region, config.InfraId.ValueString())
	secret, err := secretsmanager.NewFromConfig(dsCfg).GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: ptr.To(providerSecretArn)})
	if err != nil {
		return nil, fmt.Errorf("read provider-orchestration secret %s: %w", providerSecretArn, err)
	}
	return parseClusterConfigOverrides([]byte(ptr.Deref(secret.SecretString, string(secret.SecretBinary))))
}

func parseClusterConfigOverrides(secret []byte) (map[string]string, error) {
	var payload struct {
		ConfigOverrides json.RawMessage `json:"configOverrides"`
	}
	if err := json.Unmarshal(secret, &payload); err != nil {
		return nil, fmt.Errorf("decode provider-orchestration secret: %w", err)
	}
	if len(payload.ConfigOverrides) == 0 {
		return nil, nil
	}
	var rawOverrides map[string]json.RawMessage
	if err := json.Unmarshal(payload.ConfigOverrides, &rawOverrides); err != nil {
		return nil, fmt.Errorf("decode configOverrides: %w", err)
	}
	if rawOverrides == nil {
		return nil, fmt.Errorf("configOverrides must be an object of string values")
	}
	overrides := make(map[string]string, len(rawOverrides))
	for key, raw := range rawOverrides {
		if key == "alarmOverrides" {
			continue
		}
		var value *string
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return nil, fmt.Errorf("configOverrides[%q] must be a string", key)
		}
		overrides[key] = *value
	}
	return overrides, nil
}

func applyClusterConfigOverrides(data map[string][]byte, overrides map[string]string) {
	for key, value := range overrides {
		if _, present := data[key]; present {
			data[key] = []byte(value)
		}
	}
}
