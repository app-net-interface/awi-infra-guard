// Copyright (c) 2023 Cisco Systems, Inc. and its affiliates
// All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http:www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"fmt"

	//"github.com/app-net-interface/awi-infra-guard/connector/aws"
	"github.com/app-net-interface/awi-infra-guard/grpc/go/infrapb"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awstypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/sirupsen/logrus"
	"gopkg.in/ini.v1"

	"github.com/app-net-interface/awi-infra-guard/types"
)

const providerName = "AWS"

type Client struct {
	defaultRegion    string
	defaultAccountID string
	accountID        string
	profiles         []types.Account
	clients          map[string]awsRegionalClientSet
	creds            *infrapb.Credentials
	defaultAWSClient awsClient
	logger           *logrus.Logger
}

type awsRegionalClientSet map[string]awsClient

type awsClient struct {
	ec2Client   *ec2.Client
	lbClient    *elb.Client
	eksClient   *eks.Client
	elbv2Client *elbv2.Client
}

type regionResult struct {
	region    string
	vpcs      []types.VPC
	instances []types.Instance
	subnets   []types.Subnet
	sgs       []types.SecurityGroup
	ngws      []types.NATGateway
	acls      []types.ACL
	igws      []types.IGW
	pips      []types.PublicIP
	vpces     []types.VPCEndpoint
	routers   []types.Router
	rts       []types.RouteTable
	lbs       []types.LB
	nifs      []types.NetworkInterface
	kps       []types.KeyPair
	vpncs     []types.VPNConcentrator
	err       error
}

func GetProfiles(ctx context.Context, cfg aws.Config, logger *logrus.Logger) []types.Account {
	profiles := make([]types.Account, 0)
	configFile, err := ini.Load(config.DefaultSharedCredentialsFilename())
	if err != nil {
		logger.Errorf("Failed to determine AWS config profiles, using default profile...")
		client := sts.NewFromConfig(cfg)
		req, err := client.GetCallerIdentity(context.TODO(), &sts.GetCallerIdentityInput{})
		if err != nil {
			logger.Errorf("Failed to determine Account ID for defualt profile...")
		} else {
			profiles = []types.Account{{
				Name:     "default",
				ID:       convertString(req.Account),
				Provider: providerName,
			},
			}
		}
	} else {
		for _, v := range configFile.Sections() {
			if len(v.Keys()) == 0 {
				continue
			}
			profileName := v.Name()
			cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(cfg.Region), config.WithSharedConfigProfile(profileName))
			if err != nil {
				logger.Errorf("Failed to load config for profile %s: %v", profileName, err)
				continue
			}
			client := sts.NewFromConfig(cfg)
			req, err := client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
			if err != nil {
				logger.Errorf("Failed to determine Account ID for profile %s: %v", profileName, err)
				continue
			}
			profiles = append(profiles, types.Account{
				Name:     profileName,
				ID:       convertString(req.Account),
				Provider: providerName,
			})
		}
	}
	return profiles
}

func NewClient(ctx context.Context, logger *logrus.Logger) (*Client, error) {
	// Try to load default config, but don't fail if it doesn't exist
	defaultRegion := "us-east-1"
	var defaultAccountID string
	var defaultAWSClient awsClient

	cfg, err := config.LoadDefaultConfig(ctx)
	if err == nil && cfg.Region != "" {
		defaultRegion = cfg.Region

		// Try to get default account ID if default profile exists
		stsclient := sts.NewFromConfig(cfg)
		req, err := stsclient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
		if err != nil {
			logger.Warnf("Could not determine Account ID for default profile: %v", err)
		} else {
			defaultAccountID = convertString(req.Account)
			// Only create default clients if we successfully got the account ID
			defaultAWSClient = awsClient{
				ec2Client:   ec2.NewFromConfig(cfg),
				lbClient:    elb.NewFromConfig(cfg),
				eksClient:   eks.NewFromConfig(cfg),
				elbv2Client: elbv2.NewFromConfig(cfg),
			}
		}
	} else {
		logger.Warnf("No default AWS profile found or failed to load default config, will use named profiles only")
	}

	// Get profiles - this creates a minimal config for each profile
	profiles := GetProfiles(ctx, aws.Config{Region: defaultRegion}, logger)

	if len(profiles) == 0 {
		return nil, fmt.Errorf("no AWS profiles found - please configure at least one AWS profile")
	}

	return newClient(ctx, logger, defaultRegion, defaultAccountID, defaultAWSClient, profiles)
}

func NewClientForAccount(ctx context.Context, logger *logrus.Logger, accountID, profile string) (*Client, error) {
	if profile == "" {
		return nil, fmt.Errorf("an AWS profile is required for a scoped account")
	}
	const region = "us-east-1"
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region), config.WithSharedConfigProfile(profile))
	if err != nil {
		return nil, err
	}
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, err
	}
	if aws.ToString(identity.Account) != accountID {
		return nil, fmt.Errorf("AWS profile did not resolve to the configured account")
	}
	return newClient(ctx, logger, region, "", awsClient{}, []types.Account{
		{Name: profile, ID: accountID, Provider: providerName},
	})
}

func newClient(ctx context.Context, logger *logrus.Logger, defaultRegion, defaultAccountID string, defaultAWSClient awsClient, profiles []types.Account) (*Client, error) {
	// Use the first available profile to describe regions
	firstProfile := profiles[0]
	profileCfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion(defaultRegion),
		config.WithSharedConfigProfile(firstProfile.Name))
	if err != nil {
		return nil, fmt.Errorf("could not load config for profile %s: %v", firstProfile.Name, err)
	}

	client := ec2.NewFromConfig(profileCfg)
	allRegionsOutput, err := client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false), // Only get regions that don't require special opt-in
	})
	if err != nil {
		return nil, fmt.Errorf("could not describe regions using profile %s: %v", firstProfile.Name, err)
	}

	// Filter for enabled regions only
	var enabledRegions []awstypes.Region
	for _, region := range allRegionsOutput.Regions {
		if region.OptInStatus != nil && *region.OptInStatus != "opt-in-not-required" && *region.OptInStatus != "opted-in" {
			continue // Skip regions that aren't enabled
		}
		enabledRegions = append(enabledRegions, region)
	}
	clients, err := getAllClients(ctx, enabledRegions, profiles)
	if err != nil {
		return nil, err
	}
	return &Client{
		defaultRegion:    defaultRegion,
		defaultAccountID: defaultAccountID,
		defaultAWSClient: defaultAWSClient,
		clients:          clients,
		logger:           logger,
		profiles:         profiles,
	}, nil
}

func (c *Client) GetName() string {
	return providerName
}

func (c *Client) ListAccounts() []types.Account {
	accounts := make([]types.Account, 0, len(c.profiles))
	accounts = append(accounts, c.profiles...)
	return accounts
}

func useDefaultConfig(region, defaultRegion, profile string) bool {
	if (region == "" || region == defaultRegion) && profile == "" {
		return true
	}
	return false
}

func (c *Client) getClientsForProfileAndRegion(profile, region string) (awsClient, error) {
	if profile == "" {
		profile = "default"
	}
	clients, ok := c.clients[profile]
	if !ok {
		found := false
		for _, v := range c.profiles {
			if v.ID == profile || v.Name == profile {
				clients, ok = c.clients[v.Name]
				if !ok {
					return awsClient{}, fmt.Errorf("couldn't find client configuration for profile: %s", profile)
				}
				found = true
			}
		}
		if !found {
			return awsClient{}, fmt.Errorf("couldn't find client configuration for profile: %s", profile)
		}
	}
	if region == "" {
		region = c.defaultRegion
	}
	regionalClient, ok := clients[region]
	if !ok {
		return awsClient{}, fmt.Errorf("couldn't find client configuration for region: %s", region)
	}
	return regionalClient, nil
}

func (c *Client) getAllClientsForProfile(profile string) (awsRegionalClientSet, error) {
	if profile == "" {
		profile = "default"
	}
	clients, ok := c.clients[profile]
	if !ok {
		found := false
		for _, v := range c.profiles {
			if v.ID == profile || v.Name == profile {
				clients, ok = c.clients[v.Name]
				if !ok {
					return nil, fmt.Errorf("couldn't find client configuration for profile: %s", profile)
				}
				found = true
				return clients, nil
			}
		}
		if !found {
			return nil, fmt.Errorf("couldn't find client configuration for profile: %s", profile)
		}
	}
	return clients, nil
}

func (c *Client) getEC2ClientFromRole(ctx context.Context, region string) (*ec2.Client, error) {

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		c.logger.Errorf("unable to load SDK config, %v", err)
		return nil, err
	}
	// Initialize the Auth with IAM and STS clients
	auth := &Auth{
		iam: iam.NewFromConfig(cfg),
	}
	roleArn := c.creds.GetRoleBasedAuth().GetAwsRole().RoleArn
	sessionName := c.creds.GetRoleBasedAuth().GetAwsRole().RoleSessionName
	if c.accountID == "" {
		c.accountID = ExtractAccountID(roleArn)
	}

	// Assume the role
	output, err := auth.AssumeRole(ctx, cfg, roleArn, sessionName)
	if err != nil {
		c.logger.Errorf("Failed to assume role: %s", err)
		return nil, err
	}
	// if region == "" {
	// 	region = c.defaultRegion
	// }
	c.logger.Debugf("Assumed role for user with ARN %s and Id %s", *output.AssumedRoleUser.Arn, *output.AssumedRoleUser.AssumedRoleId)

	// Create a new configuration with the assumed role credentials
	assumedCfg, err := config.LoadDefaultConfig(ctx,
		config.WithCredentialsProvider(
			stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleArn),
		), config.WithRegion(region),
	)
	if err != nil {
		c.logger.Errorf("Failed to create assumed role configuration: %v", err)
		return nil, err
	}

	return ec2.NewFromConfig(assumedCfg), nil
}

func (c *Client) getEC2Client(ctx context.Context, account string, region string) (*ec2.Client, error) {

	// Get Client for role based auth
	if c.creds != nil && c.creds.GetRoleBasedAuth() != nil && c.creds.GetRoleBasedAuth().GetAwsRole().RoleArn != "" {
		return c.getEC2ClientFromRole(ctx, region)
	}
	if useDefaultConfig(region, c.defaultRegion, account) {
		return c.defaultAWSClient.ec2Client, nil
	}
	client, err := c.getClientsForProfileAndRegion(account, region)
	if err != nil {
		return nil, err
	}
	return client.ec2Client, nil
}

func (c *Client) getELBClient(ctx context.Context, account string, region string) (*elb.Client, error) {
	if c.creds != nil && c.creds.GetRoleBasedAuth() != nil && c.creds.GetRoleBasedAuth().GetAwsRole().RoleArn != "" {
		elbClient, _, err := c.getELBClientFromRole(ctx, region, "v1")
		return elbClient, err
	}
	if useDefaultConfig(region, c.defaultRegion, account) {
		return c.defaultAWSClient.lbClient, nil
	}
	client, err := c.getClientsForProfileAndRegion(account, region)
	if err != nil {
		return nil, err
	}
	return client.lbClient, nil
}

func (c *Client) getELBv2Client(ctx context.Context, account string, region string) (*elbv2.Client, error) {
	if c.creds != nil && c.creds.GetRoleBasedAuth() != nil && c.creds.GetRoleBasedAuth().GetAwsRole().RoleArn != "" {
		_, elbv2Client, err := c.getELBClientFromRole(ctx, region, "v2")
		return elbv2Client, err
	}
	if useDefaultConfig(region, c.defaultRegion, account) {
		return c.defaultAWSClient.elbv2Client, nil
	}
	client, err := c.getClientsForProfileAndRegion(account, region)
	if err != nil {
		return nil, err
	}
	return client.elbv2Client, nil
}

func (c *Client) getELBClientFromRole(ctx context.Context, region string, version string) (*elb.Client, *elbv2.Client, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		c.logger.Errorf("unable to load SDK config, %v", err)
		return nil, nil, err
	}

	// Initialize the Auth with IAM and STS clients
	auth := &Auth{
		iam: iam.NewFromConfig(cfg),
	}
	roleArn := c.creds.GetRoleBasedAuth().GetAwsRole().RoleArn
	sessionName := c.creds.GetRoleBasedAuth().GetAwsRole().RoleSessionName
	if c.accountID == "" {
		c.accountID = ExtractAccountID(roleArn)
	}

	// Assume the role
	output, err := auth.AssumeRole(ctx, cfg, roleArn, sessionName)
	if err != nil {
		c.logger.Errorf("Failed to assume role: %s", err)
		return nil, nil, err
	}

	c.logger.Debugf("Assumed role for user with ARN %s and Id %s", *output.AssumedRoleUser.Arn, *output.AssumedRoleUser.AssumedRoleId)

	// Create a new configuration with the assumed role credentials
	assumedCfg, err := config.LoadDefaultConfig(ctx,
		config.WithCredentialsProvider(
			stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleArn),
		), config.WithRegion(region),
	)
	if err != nil {
		c.logger.Errorf("Failed to create assumed role configuration: %v", err)
		return nil, nil, err
	}

	// Create and return both ELB and ELBv2 clients
	if version == "v1" {
		elbClient := elb.NewFromConfig(assumedCfg)
		return elbClient, nil, nil
	}
	elbv2Client := elbv2.NewFromConfig(assumedCfg)
	return nil, elbv2Client, nil
}

func (c *Client) getEKSClient(_ context.Context, account, region string) (*eks.Client, error) {
	if useDefaultConfig(region, c.defaultRegion, account) {
		return c.defaultAWSClient.eksClient, nil
	}
	client, err := c.getClientsForProfileAndRegion(account, region)
	if err != nil {
		return nil, err
	}
	return client.eksClient, nil
}

// getAllRegions retrieves all enabled regions for the AWS account.
// It accepts operationalAccountID to ensure it uses the correct context for client creation
// and returns the AWS SDK's region type.
func (c *Client) getAllRegions(ctx context.Context, operationalAccountID string) ([]awstypes.Region, error) {
	//c.logger.Debugf("[AccountID: %s] getAllRegions called.", operationalAccountID)

	// Get an EC2 client configured for the operationalAccountID.
	// DescribeRegions is a global call, but getEC2Client needs a region.
	// Using c.defaultRegion is fine here.
	// c.getEC2Client must use the operationalAccountID.
	ec2ClientService, err := c.getEC2Client(ctx, operationalAccountID, c.defaultRegion)
	if err != nil {
		c.logger.Errorf("[AccountID: %s] getAllRegions: Failed to get EC2 client: %v", operationalAccountID, err)
		return nil, fmt.Errorf("failed to get EC2 client for account %s: %w", operationalAccountID, err)
	}

	//c.logger.Debugf("[AccountID: %s] getAllRegions: Calling DescribeRegions API.", operationalAccountID)
	output, err := ec2ClientService.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false), // Typically, you want only opt-in regions
	})
	if err != nil {
		c.logger.Errorf("[AccountID: %s] getAllRegions: DescribeRegions API call failed: %v", operationalAccountID, err)
		return nil, err
	}

	// Filter for enabled regions before returning, still returning []awstypes.Region
	var enabledSdkRegions []awstypes.Region
	for _, sdkRegion := range output.Regions {
		if sdkRegion.OptInStatus != nil && *sdkRegion.OptInStatus != "opt-in-not-required" && *sdkRegion.OptInStatus != "opted-in" {
			//c.logger.Debugf("[AccountID: %s] getAllRegions: Skipping region '%s' due to OptInStatus: '%s'", operationalAccountID, aws.ToString(sdkRegion.RegionName), *sdkRegion.OptInStatus)
			continue
		}
		enabledSdkRegions = append(enabledSdkRegions, sdkRegion)
	}

	c.logger.Infof("[AccountID: %s] getAllRegions: Found %d enabled SDK regions.", operationalAccountID, len(enabledSdkRegions))
	return enabledSdkRegions, nil
}

func (c *Client) GetVPCIDForCIDR(ctx context.Context, params *infrapb.GetVPCIDForCIDRRequest) (string, error) {
	builder := newFilterBuilder()
	builder.withCIDR(params.GetCidr())
	subnets, err := c.getSubnets(ctx, params.GetAccountId(), params.GetRegion(), builder)
	if err != nil {
		return "", fmt.Errorf("could not find subnet: %v", err)
	}
	if len(subnets) != 1 {
		return "", fmt.Errorf("expected one subnet for %s found %d", params.GetCidr(), len(subnets))
	}
	return *subnets[0].VpcId, nil
}

func (c *Client) GetCIDRsForLabels(ctx context.Context, params *infrapb.GetCIDRsForLabelsRequest) ([]string, error) {
	var cidrs map[string]bool
	condition := params.GetLabels()[types.ConditionLabel]
	if condition == types.AndCondition {
		var err error
		cidrs, err = c.andConditionSubnet(ctx, params.GetAccountId(), params.GetRegion(), params.GetLabels())
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		cidrs, err = c.orConditionSubnet(ctx, params.GetAccountId(), params.GetRegion(), params.GetLabels())
		if err != nil {
			return nil, err
		}
	}
	result := make([]string, 0, len(cidrs))
	for cidr := range cidrs {
		result = append(result, cidr)
	}
	return result, nil
}

func (c *Client) GetInstancesForLabels(ctx context.Context, params *infrapb.GetInstancesForLabelsRequest) ([]types.Instance, error) {
	awsInstances, err := c.getInstancesForLabels(ctx, params.GetAccountId(), params.GetRegion(), params.GetLabels(), params.GetVpcId())
	if err != nil {
		return nil, err
	}
	return convertInstances(c.defaultAccountID, c.defaultRegion, params.GetAccountId(), params.GetRegion(), awsInstances), nil
}

func (c *Client) GetIPsForLabels(ctx context.Context, params *infrapb.GetIPsForLabelsRequest) ([]string, error) {
	var ips map[string]struct{}
	var instances []types.Instance
	condition := params.GetLabels()[types.ConditionLabel]
	if condition == types.OrCondition {
		var err error
		instances, err = c.orConditionInstance(ctx, params.GetAccountId(), params.GetRegion(), params.GetLabels())
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		instances, err = c.andConditionInstance(ctx, params.GetAccountId(), params.GetRegion(), params.GetLabels())
		if err != nil {
			return nil, err
		}
	}

	ips = make(map[string]struct{}, len(instances))
	for _, instance := range instances {
		ips[instance.PrivateIP] = struct{}{}
	}
	result := make([]string, 0, len(ips))
	for cidr := range ips {
		result = append(result, cidr)
	}
	return result, nil
}

func (c *Client) GetVPCIDWithTag(ctx context.Context, params *infrapb.GetVPCIDWithTagRequest) (string, error) {
	vpc, err := c.getVPCWithTag(ctx, params.GetAccountId(), params.GetRegion(), params.GetKey(), params.GetValue())
	if err != nil {
		return "", err
	}
	return *vpc.VpcId, nil
}

func (c *Client) GetSyncTime(id string) (types.SyncTime, error) {
	return types.SyncTime{}, nil
}

func (c *Client) andConditionSubnet(ctx context.Context, account, region string, labels map[string]string) (map[string]bool, error) {
	builder := newFilterBuilder()
	for k, v := range labels {
		if k == types.ConditionLabel {
			continue
		}
		builder.withTag(k, v)
	}
	subnets, err := c.getSubnets(ctx, account, region, builder)
	if err != nil {
		return nil, err
	}
	cidrs := make(map[string]bool, len(subnets))
	for _, subnet := range subnets {
		cidrs[*subnet.CidrBlock] = true
	}
	return cidrs, nil
}

func (c *Client) andConditionInstance(ctx context.Context, account, region string, labels map[string]string) ([]types.Instance, error) {
	builder := newFilterBuilder()
	for k, v := range labels {
		if k == types.ConditionLabel {
			continue
		}
		builder.withTag(k, v)
	}
	awsInstances, err := c.getInstances(ctx, account, region, builder)
	if err != nil {
		return nil, err
	}
	instances := convertInstances(c.defaultAccountID, c.defaultRegion, account, region, awsInstances)
	return instances, nil
}

func (c *Client) orConditionSubnet(ctx context.Context, account, region string, labels map[string]string) (map[string]bool, error) {
	cidrs := make(map[string]bool)
	for k, v := range labels {
		if k == types.ConditionLabel {
			continue
		}
		builder := newFilterBuilder()
		builder.withTag(k, v)
		subnets, err := c.getSubnets(ctx, account, region, builder)
		if err != nil {
			return nil, err
		}
		for _, subnet := range subnets {
			cidrs[*subnet.CidrBlock] = true
		}
	}
	return cidrs, nil
}

func (c *Client) orConditionInstance(ctx context.Context, account, region string, labels map[string]string) ([]types.Instance, error) {
	var instances []types.Instance
	for k, v := range labels {
		if k == types.ConditionLabel {
			continue
		}
		builder := newFilterBuilder()
		builder.withTag(k, v)
		awsInstances, err := c.getInstances(ctx, account, region, builder)
		if err != nil {
			return nil, err
		}
		// TODO this should handle duplicated (case when instance have multiple matching labels)
		instances = append(instances, convertInstances(c.defaultAccountID, c.defaultRegion, account, region, awsInstances)...)
	}
	return instances, nil
}

func (c *Client) getSubnets(ctx context.Context, account, region string, builder *filterBuilder) ([]awstypes.Subnet, error) {
	client, err := c.getEC2Client(ctx, account, region)
	if err != nil {
		return nil, err
	}

	input := &ec2.DescribeSubnetsInput{
		Filters: builder.build(),
	}
	subnets, err := client.DescribeSubnets(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("could not find subnet: %v", err)
	}
	return subnets.Subnets, nil
}

func (c *Client) getInstances(ctx context.Context, account, region string, builder *filterBuilder) ([]awstypes.Reservation, error) {
	client, err := c.getEC2Client(ctx, account, region)
	if err != nil {
		return nil, err
	}
	input := &ec2.DescribeInstancesInput{
		Filters: builder.build(),
	}
	instances, err := client.DescribeInstances(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("could not find instance: %v", err)
	}
	return instances.Reservations, nil
}

func (c *Client) getVPCWithTag(ctx context.Context, account, region, key, value string) (*awstypes.Vpc, error) {
	client, err := c.getEC2Client(ctx, account, region)
	if err != nil {
		return nil, err
	}
	builder := newFilterBuilder()
	builder.withTag(key, value)
	input := &ec2.DescribeVpcsInput{
		Filters: builder.build(),
	}
	vpcs, err := client.DescribeVpcs(ctx, input)
	if err != nil {
		return nil, err
	}
	if len(vpcs.Vpcs) != 1 {
		return nil, fmt.Errorf("expected one VPC with tag key: %s, value %s, found %d", key, value, len(vpcs.Vpcs))
	}
	return &vpcs.Vpcs[0], nil
}

func (c *Client) GetVPCIndex(ctx context.Context, vpcIndex *infrapb.GetVPCIndexRequest) (*types.VPCIndex, error) {
	// This should ideally fetch from a cache or precomputed index if not using the DB strategy.
	// For now, returning nil as the DB strategy handles the primary logic.
	return nil, fmt.Errorf("GetVPCIndex not directly implemented in AWS client; use DB strategy")
}

// Add placeholder implementation for ListVpcGraphNodes
func (c *Client) ListVpcGraphNodes(ctx context.Context, params *infrapb.ListVpcGraphNodesRequest) ([]types.VpcGraphNode, error) {
	// This logic is handled by the DB strategy, which builds nodes from existing DB data.
	// The real provider doesn't need a direct implementation unless bypassing the DB.
	return nil, fmt.Errorf("ListVpcGraphNodes not implemented directly in AWS client; use DB strategy")
}

func (c *Client) ListVpcGraphEdges(ctx context.Context, params *infrapb.ListVpcGraphEdgesRequest) ([]types.VpcGraphEdge, error) {
	// This logic is handled by the DB strategy, which builds edges from existing DB data.
	// The real provider doesn't need a direct implementation unless bypassing the DB.
	return nil, fmt.Errorf("ListVpcGraphEdges not implemented directly in AWS client; use DB strategy")
}

// Update placeholder implementation for GetVpcConnectivityGraph
func (c *Client) GetVpcConnectivityGraph(ctx context.Context, params *infrapb.GetVpcConnectivityGraphRequest) ([]types.VpcGraphNode, []types.VpcGraphEdge, error) {
	// This logic is handled by the DB strategy.
	return nil, nil, fmt.Errorf("GetVpcConnectivityGraph not implemented directly in AWS client; use DB strategy")
}

// Update placeholder implementation for GetVpcConnectionGraph
func (c *Client) GetVpcConnectionGraph(ctx context.Context, params *infrapb.GetVpcConnectionGraphRequest) (*types.VpcConnectionGraph, error) {
	// This logic is handled by the DB strategy.
	return nil, fmt.Errorf("GetVpcConnectionGraph not implemented directly in AWS client; use DB strategy")
}

// GetInstanceConnectivityGraph is a placeholder implementation.
func (c *Client) GetInstanceConnectivityGraph(ctx context.Context, params *infrapb.GetInstanceConnectivityGraphRequest) ([]types.InstanceGraphNode, []types.InstanceGraphEdge, error) {
	c.logger.Infof("GetInstanceConnectivityGraph called for AWS instance %s (Not Implemented)", params.InstanceId)
	// TODO: Implement logic to fetch instance, subnet, route table, gateways, SGs
	// and build the nodes and edges specific to AWS resources.
	return nil, nil, fmt.Errorf("GetInstanceConnectivityGraph not implemented for AWS provider")
}

func mapToTagSpecfication(m map[string]string, resourceType awstypes.ResourceType) awstypes.TagSpecification {
	tagsSpec := awstypes.TagSpecification{
		ResourceType: resourceType,
		Tags:         make([]awstypes.Tag, 0, len(m)),
	}
	for k, v := range m {
		tagsSpec.Tags = append(tagsSpec.Tags, awstypes.Tag{
			Key:   &k,
			Value: &v,
		})
	}
	return tagsSpec
}
