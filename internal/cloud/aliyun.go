package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Songxwn/netbox-glean/internal/model"
)

const (
	aliyunECSVersion = "2014-05-26"
	aliyunVPCVersion = "2016-04-28"
)

type aliyunVPC struct {
	VpcID     string `json:"VpcId"`
	VpcName   string `json:"VpcName"`
	CidrBlock string `json:"CidrBlock"`
	RegionID  string `json:"RegionId"`
	IsDefault bool   `json:"IsDefault"`
}

type aliyunSwitch struct {
	VSwitchID   string `json:"VSwitchId"`
	VSwitchName string `json:"VSwitchName"`
	VpcID       string `json:"VpcId"`
	ZoneID      string `json:"ZoneId"`
	CidrBlock   string `json:"CidrBlock"`
}

type aliyunIPSet struct {
	IPAddress []string `json:"IpAddress"`
}

type aliyunInstance struct {
	InstanceID    string `json:"InstanceId"`
	InstanceName  string `json:"InstanceName"`
	RegionID      string `json:"RegionId"`
	VpcAttributes struct {
		VpcID            string      `json:"VpcId"`
		VSwitchID        string      `json:"VSwitchId"`
		PrivateIPAddress aliyunIPSet `json:"PrivateIpAddress"`
	} `json:"VpcAttributes"`
	PublicIPAddress aliyunIPSet `json:"PublicIpAddress"`
	EipAddress      struct {
		AllocationID string `json:"AllocationId"`
		IPAddress    string `json:"IpAddress"`
	} `json:"EipAddress"`
	NetworkInterfaces struct {
		NetworkInterface []struct {
			NetworkInterfaceID string      `json:"NetworkInterfaceId"`
			MACAddress         string      `json:"MacAddress"`
			PrimaryIPAddress   string      `json:"PrimaryIpAddress"`
			PrivateIPAddress   aliyunIPSet `json:"PrivateIpAddress"`
			PublicIPAddress    aliyunIPSet `json:"PublicIpAddress"`
			AssociatedPublicIP struct {
				PublicIPAddress string `json:"PublicIpAddress"`
			} `json:"AssociatedPublicIp"`
		} `json:"NetworkInterface"`
	} `json:"NetworkInterfaces"`
}

type aliyunEIP struct {
	AllocationID string `json:"AllocationId"`
	IPAddress    string `json:"IpAddress"`
	InstanceID   string `json:"InstanceId"`
	InstanceType string `json:"InstanceType"`
	RegionID     string `json:"RegionId"`
	Status       string `json:"Status"`
}

func collectAliyun(ctx context.Context, hc *http.Client, target model.CloudTarget, logf model.LogFunc) (*model.CloudResult, error) {
	res := &model.CloudResult{Provider: target.Provider, CollectedAt: time.Now().UTC()}
	regions := target.RegionList()
	if len(regions) == 0 {
		return nil, fmt.Errorf("阿里云需要至少一个区域（Region）")
	}
	// Resolve the account identity once per run so the multi-account UI can
	// tell two accounts with the same display name apart. Custom endpoints
	// (private gateways and tests) skip STS because they usually proxy only
	// the ECS/VPC APIs.
	if target.AccountID != "" {
		res.AccountID = target.AccountID
	} else if cleanBase(target.Endpoint) == "" {
		if accountID, arn, err := aliyunCallerIdentity(ctx, hc, target); err != nil {
			res.AddWarning("读取阿里云账号身份失败: %v", err)
			logf("读取阿里云账号身份失败: %v", err)
		} else {
			res.AccountID = accountID
			logf("阿里云账号: %s", accountID)
			if arn != "" {
				logf("调用身份: %s", arn)
			}
		}
	}

	var failed int
	var lastErr error
	for _, region := range regions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		logf("阿里云区域: %s", region)
		ecsEndpoint := aliyunEndpoint(target, "ecs", region)
		vpcEndpoint := aliyunEndpoint(target, "vpc", region)
		if err := collectAliyunRegion(ctx, hc, target, region, ecsEndpoint, vpcEndpoint, res, logf); err != nil {
			failed++
			lastErr = err
			res.AddWarning("区域 %s 采集失败: %v", region, err)
			logf("区域 %s 采集失败: %v", region, err)
		}
	}
	if failed == len(regions) && lastErr != nil {
		return nil, fmt.Errorf("所有阿里云区域采集失败: %w", lastErr)
	}
	return res, nil
}

// collectAliyunRegion appends the resources of one region to res.
func collectAliyunRegion(ctx context.Context, hc *http.Client, target model.CloudTarget, region, ecsEndpoint, vpcEndpoint string, res *model.CloudResult, logf model.LogFunc) error {
	if target.CollectPrefixes {
		vpcs, err := aliyunDescribeVPCs(ctx, hc, vpcEndpoint, region, target)
		if err != nil {
			return fmt.Errorf("查询阿里云 VPC 失败: %w", err)
		}
		res.VPCs += len(vpcs)
		for _, vpc := range vpcs {
			res.Prefixes = append(res.Prefixes, model.CloudPrefix{CIDR: vpc.CidrBlock, Name: model.First(vpc.VpcName, vpc.VpcID), VPC: vpc.VpcID, Region: model.First(vpc.RegionID, region), Kind: model.CloudPrefixVPC, Provider: target.Provider})
		}
		logf("[%s] 阿里云 VPC: %d 个", region, len(vpcs))

		switches, err := aliyunDescribeSwitches(ctx, hc, vpcEndpoint, region, target)
		if err != nil {
			return fmt.Errorf("查询阿里云交换机失败: %w", err)
		}
		res.Subnets += len(switches)
		for _, sw := range switches {
			res.Prefixes = append(res.Prefixes, model.CloudPrefix{CIDR: sw.CidrBlock, Name: model.First(sw.VSwitchName, sw.VSwitchID), VPC: sw.VpcID, Region: region, Kind: model.CloudPrefixSwitch, Provider: target.Provider})
		}
		logf("[%s] 阿里云交换机: %d 个", region, len(switches))
	}

	if target.CollectInstances {
		instances, err := aliyunDescribeInstances(ctx, hc, ecsEndpoint, region, target)
		if err != nil {
			return fmt.Errorf("查询阿里云 ECS 实例失败: %w", err)
		}
		res.Instances += len(instances)
		for _, instance := range instances {
			name := model.First(instance.InstanceName, instance.InstanceID)
			for _, ip := range instance.VpcAttributes.PrivateIPAddress.IPAddress {
				res.Addresses = append(res.Addresses, model.CloudAddress{Address: ip, Name: name, InstanceID: instance.InstanceID, Kind: model.CloudAddressVM, Region: model.First(instance.RegionID, region), VPC: instance.VpcAttributes.VpcID})
			}
			for _, nic := range instance.NetworkInterfaces.NetworkInterface {
				privateIPs := nic.PrivateIPAddress.IPAddress
				if len(privateIPs) == 0 && nic.PrimaryIPAddress != "" {
					privateIPs = []string{nic.PrimaryIPAddress}
				}
				for _, ip := range privateIPs {
					res.Addresses = append(res.Addresses, model.CloudAddress{Address: ip, Name: name, InstanceID: instance.InstanceID, Interface: nic.NetworkInterfaceID, MAC: nic.MACAddress, Kind: model.CloudAddressVM, Region: model.First(instance.RegionID, region), VPC: instance.VpcAttributes.VpcID})
				}
			}
			if target.CollectPublicIPs {
				public := append([]string(nil), instance.PublicIPAddress.IPAddress...)
				if instance.EipAddress.IPAddress != "" {
					public = append(public, instance.EipAddress.IPAddress)
				}
				for _, nic := range instance.NetworkInterfaces.NetworkInterface {
					public = append(public, nic.PublicIPAddress.IPAddress...)
					if nic.AssociatedPublicIP.PublicIPAddress != "" {
						public = append(public, nic.AssociatedPublicIP.PublicIPAddress)
					}
				}
				for _, ip := range public {
					res.Addresses = append(res.Addresses, model.CloudAddress{Address: ip, Name: name, InstanceID: instance.InstanceID, Public: true, Kind: model.CloudAddressPublic, Region: model.First(instance.RegionID, region), VPC: instance.VpcAttributes.VpcID})
				}
			}
		}
		logf("[%s] 阿里云 ECS 实例: %d 个", region, len(instances))
	}

	if target.CollectPublicIPs {
		eips, err := aliyunDescribeEIPs(ctx, hc, vpcEndpoint, region, target)
		if err != nil {
			return fmt.Errorf("查询阿里云弹性公网 IP 失败: %w", err)
		}
		for _, eip := range eips {
			if eip.IPAddress == "" {
				continue
			}
			res.Addresses = append(res.Addresses, model.CloudAddress{Address: eip.IPAddress, Name: model.First(eip.InstanceID, eip.AllocationID), InstanceID: eip.InstanceID, Public: true, Kind: model.CloudAddressPublic, Region: model.First(eip.RegionID, region)})
		}
		logf("[%s] 阿里云弹性公网 IP: %d 个", region, len(eips))
	}
	return nil
}

// aliyunEndpoint resolves a regional ECS or VPC endpoint. A custom Endpoint
// may contain the {service} and {region} placeholders.
func aliyunEndpoint(target model.CloudTarget, service, region string) string {
	base := cleanBase(target.Endpoint)
	if base == "" {
		return "https://" + service + "." + region + ".aliyuncs.com"
	}
	base = strings.ReplaceAll(base, "{service}", service)
	base = strings.ReplaceAll(base, "{region}", region)
	return base
}

// aliyunGlobalEndpoint resolves a global (non regional) endpoint such as STS
// or the central ECS DescribeRegions endpoint.
func aliyunGlobalEndpoint(target model.CloudTarget, service string) string {
	base := cleanBase(target.Endpoint)
	if base == "" {
		return "https://" + service + ".aliyuncs.com"
	}
	base = strings.ReplaceAll(base, "{service}", service)
	if regions := target.RegionList(); len(regions) > 0 {
		base = strings.ReplaceAll(base, "{region}", regions[0])
	}
	return base
}

// aliyunCallerIdentity returns the account id and principal ARN that belong
// to the configured AccessKey.
func aliyunCallerIdentity(ctx context.Context, hc *http.Client, target model.CloudTarget) (string, string, error) {
	var raw struct {
		AccountID string `json:"AccountId"`
		UserID    string `json:"UserId"`
		Arn       string `json:"Arn"`
	}
	if err := aliyunCall(ctx, hc, aliyunGlobalEndpoint(target, "sts"), "2015-04-01", "GetCallerIdentity", url.Values{}, target, &raw); err != nil {
		return "", "", err
	}
	return model.First(raw.AccountID, raw.UserID), raw.Arn, nil
}

// AliyunAccountInfo describes a successful Alibaba Cloud credential test.
type AliyunAccountInfo struct {
	AccountID string   `json:"account_id"`
	Arn       string   `json:"arn,omitempty"`
	Regions   []string `json:"regions,omitempty"`
	Warning   string   `json:"warning,omitempty"`
}

// TestAliyun validates the AccessKey and returns the account identity plus
// the regions available to it. Listing regions is best effort: accounts that
// only have VPC permissions (or a custom endpoint) still pass the test.
func TestAliyun(ctx context.Context, target model.CloudTarget) (AliyunAccountInfo, error) {
	hc := newHTTPClient(target.Insecure)
	accountID, arn, err := aliyunCallerIdentity(ctx, hc, target)
	if err != nil {
		return AliyunAccountInfo{}, fmt.Errorf("校验阿里云身份失败: %w", err)
	}
	info := AliyunAccountInfo{AccountID: accountID, Arn: arn}
	regions, err := aliyunDescribeRegions(ctx, hc, target)
	if err != nil {
		info.Warning = "读取区域列表失败: " + err.Error()
		return info, nil
	}
	info.Regions = regions
	return info, nil
}

func aliyunDescribeRegions(ctx context.Context, hc *http.Client, target model.CloudTarget) ([]string, error) {
	var raw struct {
		Regions struct {
			Region []struct {
				RegionID string `json:"RegionId"`
			} `json:"Region"`
		} `json:"Regions"`
	}
	if err := aliyunCall(ctx, hc, aliyunGlobalEndpoint(target, "ecs"), aliyunECSVersion, "DescribeRegions", url.Values{}, target, &raw); err != nil {
		return nil, err
	}
	regions := make([]string, 0, len(raw.Regions.Region))
	for _, region := range raw.Regions.Region {
		if region.RegionID != "" {
			regions = append(regions, region.RegionID)
		}
	}
	return regions, nil
}

func aliyunCall(ctx context.Context, hc *http.Client, endpoint, version, action string, params url.Values, target model.CloudTarget, out any) error {
	u := aliyunURL(endpoint, version, action, params, target.AccessKey, target.SecretKey, time.Now())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	data, err := doRequest(ctx, hc, req)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析阿里云响应失败: %w", err)
	}
	return nil
}

func aliyunDescribeVPCs(ctx context.Context, hc *http.Client, endpoint, region string, target model.CloudTarget) ([]aliyunVPC, error) {
	var out []aliyunVPC
	for page := 1; page <= maxPages; page++ {
		var raw struct {
			TotalCount int `json:"TotalCount"`
			Vpcs       struct {
				VPC []aliyunVPC `json:"Vpc"`
			} `json:"Vpcs"`
		}
		params := url.Values{}
		params.Set("RegionId", region)
		params.Set("PageNumber", strconv.Itoa(page))
		params.Set("PageSize", strconv.Itoa(pageSize))
		if err := aliyunCall(ctx, hc, endpoint, aliyunVPCVersion, "DescribeVpcs", params, target, &raw); err != nil {
			return nil, err
		}
		out = append(out, raw.Vpcs.VPC...)
		if len(raw.Vpcs.VPC) == 0 || len(out) >= raw.TotalCount {
			break
		}
	}
	return out, nil
}

func aliyunDescribeSwitches(ctx context.Context, hc *http.Client, endpoint, region string, target model.CloudTarget) ([]aliyunSwitch, error) {
	var out []aliyunSwitch
	for page := 1; page <= maxPages; page++ {
		var raw struct {
			TotalCount int `json:"TotalCount"`
			VSwitches  struct {
				VSwitch []aliyunSwitch `json:"VSwitch"`
			} `json:"VSwitches"`
		}
		params := url.Values{}
		params.Set("RegionId", region)
		params.Set("PageNumber", strconv.Itoa(page))
		params.Set("PageSize", strconv.Itoa(pageSize))
		if err := aliyunCall(ctx, hc, endpoint, aliyunVPCVersion, "DescribeVSwitches", params, target, &raw); err != nil {
			return nil, err
		}
		out = append(out, raw.VSwitches.VSwitch...)
		if len(raw.VSwitches.VSwitch) == 0 || len(out) >= raw.TotalCount {
			break
		}
	}
	return out, nil
}

func aliyunDescribeInstances(ctx context.Context, hc *http.Client, endpoint, region string, target model.CloudTarget) ([]aliyunInstance, error) {
	var out []aliyunInstance
	for page := 1; page <= maxPages; page++ {
		var raw struct {
			TotalCount int `json:"TotalCount"`
			Instances  struct {
				Instance []aliyunInstance `json:"Instance"`
			} `json:"Instances"`
		}
		params := url.Values{}
		params.Set("RegionId", region)
		params.Set("PageNumber", strconv.Itoa(page))
		params.Set("PageSize", strconv.Itoa(pageSize))
		if err := aliyunCall(ctx, hc, endpoint, aliyunECSVersion, "DescribeInstances", params, target, &raw); err != nil {
			return nil, err
		}
		out = append(out, raw.Instances.Instance...)
		if len(raw.Instances.Instance) == 0 || len(out) >= raw.TotalCount {
			break
		}
	}
	return out, nil
}

func aliyunDescribeEIPs(ctx context.Context, hc *http.Client, endpoint, region string, target model.CloudTarget) ([]aliyunEIP, error) {
	var out []aliyunEIP
	for page := 1; page <= maxPages; page++ {
		var raw struct {
			TotalCount   int `json:"TotalCount"`
			EipAddresses struct {
				EIP []aliyunEIP `json:"EipAddress"`
			} `json:"EipAddresses"`
		}
		params := url.Values{}
		params.Set("RegionId", region)
		params.Set("PageNumber", strconv.Itoa(page))
		params.Set("PageSize", strconv.Itoa(pageSize))
		if err := aliyunCall(ctx, hc, endpoint, aliyunVPCVersion, "DescribeEipAddresses", params, target, &raw); err != nil {
			return nil, err
		}
		out = append(out, raw.EipAddresses.EIP...)
		if len(raw.EipAddresses.EIP) == 0 || len(out) >= raw.TotalCount {
			break
		}
	}
	return out, nil
}
