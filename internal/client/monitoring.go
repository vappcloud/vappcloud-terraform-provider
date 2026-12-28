package client

// MonitoringStorage is the account's one store of metrics and logs. An account
// without one answers with the state "absent", never with 404.
type MonitoringStorage struct {
	State            string  `json:"state"`
	Reason           string  `json:"reason"`
	ID               string  `json:"destinationId"`
	OperationState   string  `json:"operationState"`
	NodePoolID       string  `json:"nodePoolId"`
	NodePoolName     string  `json:"nodePoolName"`
	OfflineDeviceIDs []int64 `json:"offlineDeviceIds"`
}

type MonitoringSettings struct {
	MetricsRetentionDays int64 `json:"metricsRetentionDays"`
	LogsRetentionDays    int64 `json:"logsRetentionDays"`
	LogsDiskLimitGiB     int64 `json:"logsDiskLimitGib"`
}

type MonitoringVMM struct {
	VMMID    string `json:"vmmId"`
	State    string `json:"state"`
	Reason   string `json:"reason"`
	Required bool   `json:"required"`
}

type MonitoringVMMList struct {
	Items []MonitoringVMM `json:"items"`
}

// MonitoringAlertRule is written with the same names it is read with.
type MonitoringAlertRule struct {
	ID        string  `json:"id,omitempty"`
	Name      string  `json:"name"`
	AppID     string  `json:"appId"`
	Metric    string  `json:"metric"`
	Class     string  `json:"class"`
	Agg       string  `json:"agg"`
	Op        string  `json:"op"`
	Threshold float64 `json:"threshold"`
	ForSecs   int64   `json:"forSecs"`
	Severity  string  `json:"severity"`
	Enabled   bool    `json:"enabled"`
}

type MonitoringAlertRules struct {
	Rules []MonitoringAlertRule `json:"rules"`
}
