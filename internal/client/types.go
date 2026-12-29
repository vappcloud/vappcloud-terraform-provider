package client

import (
	"bytes"
	"encoding/json"
	"time"
)

type APIError struct {
	StatusCode int               `json:"-"`
	Code       string            `json:"code"`
	Message    string            `json:"message"`
	RequestID  string            `json:"requestId"`
	Retryable  bool              `json:"retryable"`
	Details    map[string]string `json:"details,omitempty"`
	RetryAfter time.Duration     `json:"-"`
}

func (e *APIError) Error() string {
	if e.RequestID == "" {
		return e.Code + ": " + e.Message
	}
	return e.Code + ": " + e.Message + " (request_id=" + e.RequestID + ")"
}

type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"nextCursor,omitempty"`
}

type Operation struct {
	ID            string         `json:"id"`
	CorrelationID string         `json:"correlationId"`
	ResourceID    string         `json:"resourceId"`
	Kind          string         `json:"kind"`
	State         string         `json:"state"`
	RequestID     string         `json:"requestId,omitempty"`
	Error         *APIError      `json:"error,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	CreatedAt     time.Time      `json:"createdAt"`
	UpdatedAt     time.Time      `json:"updatedAt"`
}

type Mutation[T any] struct {
	Resource      T         `json:"resource"`
	Operation     Operation `json:"operation"`
	OperationID   string    `json:"operationId,omitempty"`
	CorrelationID string    `json:"correlationId,omitempty"`
}

// UnmarshalJSON accepts both asynchronous lifecycle envelopes and synchronous resource responses. Compute, VMM,
// and application work returns a durable operation; account and device metadata changes complete synchronously.
func (m *Mutation[T]) UnmarshalJSON(data []byte) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	if _, wrapped := probe["resource"]; !wrapped {
		return json.Unmarshal(bytes.TrimSpace(data), &m.Resource)
	}
	type mutationAlias Mutation[T]
	return json.Unmarshal(data, (*mutationAlias)(m))
}

type Account struct {
	ID              string    `json:"id"`
	NumericID       int64     `json:"numericId,omitempty"`
	Name            string    `json:"name"`
	Description     string    `json:"description,omitempty"`
	ResourceVersion Version   `json:"resourceVersion"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type Device struct {
	ID              string    `json:"id"`
	AccountID       string    `json:"accountId"`
	Name            string    `json:"name"`
	State           string    `json:"state"`
	DefaultVMMID    string    `json:"defaultVmmId,omitempty"`
	ResourceVersion Version   `json:"resourceVersion"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type ComputeInstance struct {
	ID              string    `json:"id"`
	AccountID       string    `json:"accountId"`
	DeviceID        string    `json:"deviceId"`
	DefaultVMMID    string    `json:"defaultVmmId,omitempty"`
	CloudConnection string    `json:"cloudConnectionId"`
	Region          string    `json:"region"`
	Size            string    `json:"size"`
	Image           string    `json:"image"`
	Name            string    `json:"name"`
	State           string    `json:"state"`
	ResourceVersion Version   `json:"resourceVersion"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type VMM struct {
	ID                 string    `json:"id"`
	AccountID          string    `json:"accountId"`
	DeviceID           string    `json:"deviceId"`
	Name               string    `json:"name"`
	CPUCores           int64     `json:"cpuCores"`
	MemoryMB           int64     `json:"memoryMb"`
	DiskMB             int64     `json:"diskMb"`
	DeletionProtection bool      `json:"deletionProtection"`
	RetainDisk         bool      `json:"retainDisk"`
	IsDefault          bool      `json:"isDefault"`
	Management         string    `json:"management"`
	State              string    `json:"state"`
	Health             string    `json:"health"`
	DesiredRevision    Version   `json:"desiredRevision"`
	ObservedRevision   Version   `json:"observedRevision"`
	ResourceVersion    Version   `json:"resourceVersion"`
	InstanceProfileID  string    `json:"instanceProfileId,omitempty"`
	InstanceProfileARN string    `json:"instanceProfileArn,omitempty"`
	InstanceRoleID     string    `json:"instanceRoleId,omitempty"`
	InstanceRoleARN    string    `json:"instanceRoleArn,omitempty"`
	Operation          Operation `json:"operation"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

type Placement struct {
	VMMID        string `json:"vmmId"`
	ReplicaCount int64  `json:"replicaCount"`
}

type ApplicationSource struct {
	Kind               string `json:"kind"`
	MarketplaceAppID   string `json:"marketplaceApplicationId,omitempty"`
	MarketplaceVersion string `json:"marketplaceVersionId,omitempty"`
	GitHubConnectionID string `json:"githubConnectionId,omitempty"`
	Repository         string `json:"repository,omitempty"`
	Ref                string `json:"ref,omitempty"`
}

type ApplicationInstance struct {
	ID                  string            `json:"id"`
	NumericID           int64             `json:"numericId,omitempty"`
	AccountID           string            `json:"accountId"`
	Name                string            `json:"name"`
	Description         string            `json:"description,omitempty"`
	Source              ApplicationSource `json:"source"`
	Placements          []Placement       `json:"placements"`
	SecretIDs           []string          `json:"secretIds,omitempty"`
	LoadBalancingPolicy string            `json:"loadBalancingPolicy"`
	State               string            `json:"state"`
	ReadyReplicas       int64             `json:"readyReplicas"`
	DesiredReplicas     int64             `json:"desiredReplicas"`
	ResourceVersion     Version           `json:"resourceVersion"`
	Operation           Operation         `json:"operation"`
	CreatedAt           time.Time         `json:"createdAt"`
	UpdatedAt           time.Time         `json:"updatedAt"`
	// Install intent, as created. Empty from APIs that predate it, and pool /
	// pool selector are empty for installs made before the API stored them.
	CPUCores       float64                  `json:"cpuCores,omitempty"`
	MemoryMB       Version                  `json:"memoryMb,omitempty"`
	Type           string                   `json:"type,omitempty"`
	Pool           string                   `json:"pool,omitempty"`
	PoolSelector   *ApplicationPoolSelector `json:"poolSelector,omitempty"`
	TopologySpread *TopologySpread          `json:"topologySpread,omitempty"`
	// GitHub applications only.
	Build *RepositoryBuild `json:"build,omitempty"`
	// The latest rolling change of cpu, memory or source. Empty before the first one.
	ConfigurationRollout *ConfigurationRollout `json:"configurationRollout,omitempty"`
}

type ConfigurationRollout struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Set when the rollout replaces one replica and keeps the configuration.
	ReplacementReplicaID string `json:"replacementReplicaVappId,omitempty"`
}

type RepositoryBuild struct {
	AppType        string                `json:"appType,omitempty"`
	Version        string                `json:"version,omitempty"`
	Port           int64                 `json:"port,omitempty"`
	InstallCommand string                `json:"installCommand,omitempty"`
	BuildCommand   string                `json:"buildCommand,omitempty"`
	StartCommand   string                `json:"startCommand,omitempty"`
	Interface      *ApplicationInterface `json:"interface,omitempty"`
}

type ApplicationInterface struct {
	AllowDynamicInputs bool              `json:"allowDynamicInputs,omitempty"`
	Inputs             []InterfaceInput  `json:"inputs,omitempty"`
	Outputs            []InterfaceOutput `json:"outputs,omitempty"`
}

type InterfaceInput struct {
	ID           string `json:"id,omitempty"`
	Key          string `json:"key"`
	Type         string `json:"type,omitempty"`
	Sensitive    bool   `json:"sensitive,omitempty"`
	Required     bool   `json:"required,omitempty"`
	Description  string `json:"description,omitempty"`
	DefaultValue string `json:"defaultValue,omitempty"`
}

type InterfaceOutput struct {
	ID          string                `json:"id,omitempty"`
	Key         string                `json:"key"`
	Type        string                `json:"type,omitempty"`
	Sensitive   bool                  `json:"sensitive,omitempty"`
	Description string                `json:"description,omitempty"`
	Source      InterfaceOutputSource `json:"source"`
}

type InterfaceOutputSource struct {
	Kind    string `json:"kind"`
	Service string `json:"service,omitempty"`
	Scheme  string `json:"scheme,omitempty"`
	InputID string `json:"inputId,omitempty"`
}

type ApplicationPoolSelector struct {
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

type TopologySpread struct {
	MaxSkew           int64  `json:"maxSkew,omitempty"`
	WhenUnsatisfiable string `json:"whenUnsatisfiable,omitempty"`
}

type NamedItem struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	State        string `json:"state,omitempty"`
	Metadata     any    `json:"metadata,omitempty"`
	MetadataJSON string `json:"metadataJson,omitempty"`
}

type IAMPolicy struct {
	ID             string    `json:"id"`
	OrganizationID int64     `json:"organizationId"`
	Name           string    `json:"name"`
	Description    string    `json:"description,omitempty"`
	Managed        bool      `json:"managed"`
	ARN            string    `json:"arn"`
	DefaultVersion string    `json:"defaultVersion"`
	DocumentJSON   string    `json:"documentJson"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type IAMPolicyVersion struct {
	PolicyID     string    `json:"policyId"`
	Version      string    `json:"version"`
	DocumentJSON string    `json:"documentJson"`
	IsDefault    bool      `json:"isDefault"`
	CreatedAt    time.Time `json:"createdAt"`
}

type IAMPolicyAttachment struct {
	PolicyID   string    `json:"policyId"`
	PolicyARN  string    `json:"policyArn"`
	PolicyName string    `json:"policyName"`
	TargetType string    `json:"targetType"`
	TargetID   string    `json:"targetId"`
	CreatedBy  string    `json:"createdBy"`
	CreatedAt  time.Time `json:"createdAt"`
}

// IAMRole is an account-scoped IAM role. Name is the immutable identifier
// used in the ARN; DisplayName is the editable label.
type IAMRole struct {
	ID                   string   `json:"id"`
	OrganizationID       int64    `json:"organizationId"`
	Name                 string   `json:"name"`
	DisplayName          string   `json:"displayName"`
	Description          string   `json:"description,omitempty"`
	ResourceVersion      Version  `json:"resourceVersion"`
	ARN                  string   `json:"arn"`
	AssumeRolePolicyJSON string   `json:"assumeRolePolicyJson"`
	MaxSessionDuration   int64    `json:"maxSessionDuration"`
	Origin               string   `json:"origin,omitempty"`
	Protected            bool     `json:"protected,omitempty"`
	AccountID            int64    `json:"accountId,omitempty"`
	AccountName          string   `json:"accountName,omitempty"`
	PolicyIDs            []string `json:"policyIds"`
	AssignmentScope      string   `json:"assignmentScope"`
}

type IAMGroup struct {
	ID             string    `json:"id"`
	OrganizationID int64     `json:"organizationId"`
	Name           string    `json:"name"`
	ARN            string    `json:"arn"`
	MemberCount    int64     `json:"memberCount"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type IAMGroupMembers struct {
	PrincipalIDs []string `json:"principalIds"`
}

// NamedCIDR is a reusable, account-scoped set of IPv4 CIDRs that security
// group rules can reference as a peer.
type NamedCIDR struct {
	ID        string   `json:"id"`
	AccountID int64    `json:"accountId"`
	Name      string   `json:"name"`
	CIDRs     []string `json:"cidrs"`
	Revision  Version  `json:"revision"`
}

type NamedCIDRList struct {
	NamedCIDRs []NamedCIDR `json:"namedCidrs"`
}

type SecurityGroupRule struct {
	ID              string  `json:"id"`
	SecurityGroupID string  `json:"securityGroupId"`
	Direction       string  `json:"direction"`
	Protocol        string  `json:"protocol"`
	FromPort        int64   `json:"fromPort"`
	ToPort          int64   `json:"toPort"`
	PeerType        string  `json:"peerType"`
	PeerID          string  `json:"peerId"`
	PeerCIDR        string  `json:"peerCidr"`
	Description     string  `json:"description"`
	Revision        Version `json:"revision"`
}

type SecurityGroup struct {
	ID          string              `json:"id"`
	AccountID   int64               `json:"accountId"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	IsDefault   bool                `json:"isDefault"`
	Revision    Version             `json:"revision"`
	Rules       []SecurityGroupRule `json:"rules"`
}

type SecurityGroupList struct {
	SecurityGroups []SecurityGroup `json:"securityGroups"`
}

type SecurityGroupAttachment struct {
	ID              string  `json:"id"`
	SecurityGroupID string  `json:"securityGroupId"`
	TargetType      string  `json:"targetType"`
	TargetID        string  `json:"targetId"`
	VMMID           string  `json:"vmmId"`
	Revision        Version `json:"revision"`
}

type SecurityGroupAttachmentList struct {
	Attachments []SecurityGroupAttachment `json:"attachments"`
}

// CloudConnection is an organization-scoped cloud provider connection. The
// provider API token is write-only and never returned.
type CloudConnection struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	State         string `json:"state"`
	StateReason   string `json:"stateReason"`
	ProjectUUID   string `json:"projectUuid"`
	DefaultRegion string `json:"defaultRegion"`
	AuthMethod    string `json:"authMethod"`
	CreatedAt     string `json:"createdAt"`
	UpdatedAt     string `json:"updatedAt"`
}

// CIDRPool is an account-scoped IPv4 address pool. Devices, VMMs and vApps
// draw their addresses from the default pool of each purpose.
type CIDRPool struct {
	ID               string   `json:"id"`
	AccountID        int64    `json:"accountId"`
	Name             string   `json:"name"`
	Purpose          string   `json:"purpose"`
	CIDR             string   `json:"cidr"`
	AllocationPrefix int64    `json:"allocationPrefix"`
	IsDefault        bool     `json:"isDefault"`
	ZoneBlockPrefix  int64    `json:"zoneBlockPrefix"`
	AllocationCount  Version  `json:"allocationCount"`
	Capacity         Version  `json:"capacity"`
	Revision         Version  `json:"revision"`
	Ranges           []string `json:"ranges"`
}

type CIDRPoolList struct {
	Pools []CIDRPool `json:"pools"`
}

// NodePool is the /v2/node-pools view (camelCase; int64 fields arrive quoted).
type NodePool struct {
	ID              string                      `json:"id"`
	AccountID       string                      `json:"accountId"`
	Name            string                      `json:"name"`
	ResourceVersion Version                     `json:"resourceVersion"`
	Deleting        bool                        `json:"deleting"`
	CreatedAt       string                      `json:"createdAt"`
	Labels          map[string]string           `json:"labels"`
	Template        NodePoolTemplate            `json:"template"`
	Zones           []Version                   `json:"zones"`
	Requirements    []NodePoolDeviceRequirement `json:"requirements"`
	Limits          NodePoolLimits              `json:"limits"`
	Disruption      NodePoolDisruption          `json:"disruption"`
	Members         []NodePoolMember            `json:"members"`
	ZoneStatuses    []NodePoolZoneStatus        `json:"zoneStatuses"`
	Cordoned        bool                        `json:"cordoned"`
	LimitReason     string                      `json:"limitReason"`
}

type NodePoolTemplate struct {
	Capacity    string                `json:"capacity"`
	Size        string                `json:"size"`
	Arch        string                `json:"arch,omitempty"`
	CustomShape *CapacityMachineShape `json:"customShape,omitempty"`
	Image       NodePoolImageRef      `json:"image"`
}

type NodePoolImageRef struct {
	Name     string `json:"name"`
	Revision *int64 `json:"revision,omitempty"`
}

type CapacityMachineShape struct {
	CPUCores     float64 `json:"cpuCores"`
	MemoryMB     int64   `json:"memoryMb"`
	DiskMB       int64   `json:"diskMb"`
	Architecture string  `json:"architecture"`
}

type NodePoolDeviceRequirement struct {
	Label  string   `json:"label"`
	Values []string `json:"values"`
}

type NodePoolLimits struct {
	Min    *int64   `json:"min,omitempty"`
	Max    *int64   `json:"max,omitempty"`
	CPU    *float64 `json:"cpu,omitempty"`
	Memory *Version `json:"memory,omitempty"`
}

type NodePoolDisruption struct {
	ConsolidateAfter *int64 `json:"consolidateAfter,omitempty"`
	Budget           *int64 `json:"budget,omitempty"`
}

type NodePoolMember struct {
	ID       string  `json:"id"`
	ZoneID   Version `json:"zoneId"`
	DeviceID int64   `json:"deviceId"`
	VMMID    string  `json:"vmmId"`
	// Conditions such as READY, each true or false.
	Conditions []NodePoolMemberCondition `json:"conditions"`
}

type NodePoolMemberCondition struct {
	Type   string `json:"type"`
	Status bool   `json:"status"`
}

type NodePoolZoneStatus struct {
	ZoneID Version `json:"zoneId"`
	Name   string  `json:"name"`
	Ready  int64   `json:"ready"`
	Wanted int64   `json:"wanted"`
	Reason string  `json:"reason"`
}

// ZoneList is GET /zones (device service; int64 ids arrive quoted).
type ZoneList struct {
	Zones []Zone `json:"zones"`
}

type Zone struct {
	ID     Version `json:"id"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Region string  `json:"region"`
}

// Redis is the /v1/redis view of a managed cache.
type Redis struct {
	ID                string           `json:"id"`
	AccountID         string           `json:"accountId"`
	Name              string           `json:"name"`
	Status            string           `json:"status"`
	StatusReason      string           `json:"statusReason"`
	Engine            RedisEngine      `json:"engine"`
	Profile           string           `json:"profile"`
	EvictionPolicy    string           `json:"evictionPolicy"`
	Connection        *RedisConnection `json:"connection,omitempty"`
	PasswordAvailable bool             `json:"passwordAvailable"`
	Operations        []RedisOperation `json:"operations"`
	CreatedAt         string           `json:"createdAt"`
	PlacementKind     string           `json:"placementKind"`
	NodePoolID        string           `json:"nodePoolId"`
	PoolState         string           `json:"poolState"`
	PoolMessage       string           `json:"poolMessage"`
	// MemberCount is absent on platforms that only run single caches.
	MemberCount int64 `json:"memberCount"`
}

type RedisEngine struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type RedisConnection struct {
	Host          string   `json:"host"`
	Port          int64    `json:"port"`
	Username      string   `json:"username"`
	Members       []string `json:"members"`
	Sentinels     []string `json:"sentinels"`
	SentinelPort  int64    `json:"sentinelPort"`
	SentinelGroup string   `json:"sentinelGroup"`
}

type RedisOperation struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

// RedisMutation carries the cache and the operation that changes it. Its
// operation is polled on the cache itself, not on /v1/operations.
type RedisMutation struct {
	Resource    Redis  `json:"resource"`
	OperationID string `json:"operationId"`
}

type RedisPassword struct {
	Password string `json:"password"`
}

type RedisCACertificate struct {
	PEM string `json:"pem"`
}
