package client

// LoadBalancer is the /v1/load-balancers view. A draft only serves traffic
// once it was applied; ActiveConfig is what the gateways run.
type LoadBalancer struct {
	ID              string                  `json:"id"`
	Name            string                  `json:"name"`
	Status          string                  `json:"status"`
	StatusReason    string                  `json:"statusReason"`
	Placement       LoadBalancerPlacement   `json:"placement"`
	ActiveRevision  Version                 `json:"activeRevision"`
	DesiredRevision Version                 `json:"desiredRevision"`
	DraftRevision   Version                 `json:"draftRevision"`
	ActiveConfig    *LoadBalancerConfig     `json:"activeConfig,omitempty"`
	DraftConfig     *LoadBalancerConfig     `json:"draftConfig,omitempty"`
	Gateways        []LoadBalancerGateway   `json:"gateways"`
	Operations      []LoadBalancerOperation `json:"operations"`
	CreatedAt       string                  `json:"createdAt"`
}

type LoadBalancerPlacement struct {
	Kind                 string   `json:"kind"`
	ProviderConnectionID string   `json:"providerConnectionId,omitempty"`
	Region               string   `json:"region,omitempty"`
	NetworkID            string   `json:"networkId,omitempty"`
	DeviceIDs            []string `json:"deviceIds,omitempty"`
	GatewayCount         int64    `json:"gatewayCount,omitempty"`
	NodePoolID           string   `json:"nodePoolId,omitempty"`
}

type LoadBalancerConfig struct {
	Domain           string                    `json:"domain"`
	DNSMode          string                    `json:"dnsMode"`
	HTTPRedirect     bool                      `json:"httpRedirect"`
	DefaultResponse  LoadBalancerResponse      `json:"defaultResponse"`
	Rules            []LoadBalancerRule        `json:"rules"`
	TargetGroups     []LoadBalancerTargetGroup `json:"targetGroups"`
	CloudflareZoneID string                    `json:"cloudflareZoneId,omitempty"`
	Listeners        []LoadBalancerListener    `json:"listeners"`
}

type LoadBalancerResponse struct {
	StatusCode int64  `json:"statusCode"`
	Body       string `json:"body"`
}

type LoadBalancerRule struct {
	ID             string `json:"id"`
	Priority       int64  `json:"priority"`
	Hostname       string `json:"hostname"`
	PathPrefix     string `json:"pathPrefix"`
	TargetGroupID  string `json:"targetGroupId"`
	TimeoutSeconds int64  `json:"timeoutSeconds"`
	Websocket      bool   `json:"websocket"`
}

type LoadBalancerTargetGroup struct {
	ID                    string                        `json:"id"`
	Name                  string                        `json:"name"`
	ApplicationInstanceID int64                         `json:"applicationInstanceId"`
	BackendPort           int64                         `json:"backendPort"`
	HealthCheck           LoadBalancerHealthCheck       `json:"healthCheck"`
	PlacementWeights      []LoadBalancerPlacementWeight `json:"placementWeights"`
}

type LoadBalancerHealthCheck struct {
	Path               string `json:"path"`
	IntervalSeconds    int64  `json:"intervalSeconds"`
	TimeoutSeconds     int64  `json:"timeoutSeconds"`
	HealthyThreshold   int64  `json:"healthyThreshold"`
	UnhealthyThreshold int64  `json:"unhealthyThreshold"`
	DrainSeconds       int64  `json:"drainSeconds"`
}

type LoadBalancerPlacementWeight struct {
	Placement         string `json:"placement"`
	Weight            int64  `json:"weight"`
	MinHealthyPercent int64  `json:"minHealthyPercent"`
	Priority          int64  `json:"priority"`
}

type LoadBalancerListener struct {
	ID              string               `json:"id"`
	Protocol        string               `json:"protocol"`
	Port            int64                `json:"port"`
	DefaultResponse LoadBalancerResponse `json:"defaultResponse"`
	RuleIDs         []string             `json:"ruleIds"`
}

type LoadBalancerGateway struct {
	PublicIP   string `json:"publicIp"`
	ServiceVIP string `json:"serviceVip"`
}

type LoadBalancerOperation struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

type LoadBalancerMutation struct {
	Resource    LoadBalancer `json:"resource"`
	OperationID string       `json:"operationId"`
}

type LoadBalancerPreview struct {
	PreviewToken            string   `json:"previewToken"`
	CanApply                bool     `json:"canApply"`
	AcknowledgementRequired bool     `json:"acknowledgementRequired"`
	Warnings                []string `json:"warnings"`
}
