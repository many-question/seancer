// Package proto contains the shared v1 HTTP wire types and payload rules.
package proto

import (
	"encoding/json"
	"regexp"
	"time"
)

type Resources struct {
	CPU         int64 `json:"cpu"`
	MemoryMB    int64 `json:"memory_mb"`
	MaxRuntimeS int64 `json:"max_runtime_s"`
}

type ServiceLimits struct {
	Resources
	MaxPerUser int64 `json:"max_per_user"`
}

type Limits struct {
	MaxUserCPU      int64          `json:"max_user_cpu,omitempty"`
	MaxUserMemoryMB int64          `json:"max_user_memory_mb,omitempty"`
	Call            *Resources     `json:"call,omitempty"`
	Batch           *Resources     `json:"batch,omitempty"`
	Service         *ServiceLimits `json:"service,omitempty"`
	MaxActiveTasks  int64          `json:"max_active_tasks"`
	MaxBatchSubmit  int64          `json:"max_batch_submit"`
	StorageBytes    int64          `json:"storage_bytes"`
	MaxUploadBytes  int64          `json:"max_upload_bytes"`
	MaxWaitS        int64          `json:"max_wait_s"`
}

type HostResource struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

type StoragePrice struct {
	Unit            string  `json:"unit"`
	StoragePerGBMin float64 `json:"storage_per_gb_min"`
	Multiplier      float64 `json:"multiplier,omitempty"`
}

type RelayInfo struct {
	Name string `json:"name"`
}

var relayName = regexp.MustCompile(`^[A-Za-z0-9._-]{2,}$`)

func ValidRelayName(s string) bool { return s != ".." && relayName.MatchString(s) }

type HostLoad struct {
	CPUCount int64   `json:"cpu_count"`
	Load1    float64 `json:"load1"`
	Load5    float64 `json:"load5"`
}
type UserCapacity struct {
	UsedCPU      int64 `json:"used_cpu"`
	UsedMemoryMB int64 `json:"used_memory_mb"`
	FreeCPU      int64 `json:"free_cpu"`
	FreeMemoryMB int64 `json:"free_memory_mb"`
}

type Capacity struct {
	TotalCPU      int64 `json:"total_cpu"`
	FreeCPU       int64 `json:"free_cpu"`
	TotalMemoryMB int64 `json:"total_memory_mb"`
	FreeMemoryMB  int64 `json:"free_memory_mb"`
	ReservedTasks int64 `json:"reserved_tasks"`
}

type Info struct {
	Draining     bool           `json:"draining,omitempty"`
	DrainReason  string         `json:"drain_reason,omitempty"`
	HostLoad     *HostLoad      `json:"host_load,omitempty"`
	UserCapacity *UserCapacity  `json:"user_capacity,omitempty"`
	Capacity     *Capacity      `json:"capacity,omitempty"`
	Relays       []RelayInfo    `json:"relays,omitempty"`
	InstanceID   string         `json:"instance_id"`
	Name         string         `json:"name"`
	Protocol     string         `json:"protocol"`
	User         string         `json:"user"`
	Price        StoragePrice   `json:"price"`
	Limits       Limits         `json:"limits"`
	Resources    []HostResource `json:"resources"`
	Features     []string       `json:"features"`
}

type KindRequest struct{ Kind string }
type KindsResponse struct {
	Items []Kind `json:"items"`
}

type Kind struct {
	Catalog          json.RawMessage   `json:"catalog,omitempty"`
	Kind             string            `json:"kind"`
	Title            string            `json:"title"`
	Description      string            `json:"description"`
	Modes            []Mode            `json:"modes"`
	Version          *string           `json:"version,omitempty"`
	DefaultResources *Resources        `json:"default_resources,omitempty"`
	Inputs           map[string]string `json:"inputs,omitempty"`
	Outputs          map[string]string `json:"outputs,omitempty"`
	Params           json.RawMessage   `json:"params,omitempty"`
	Examples         []Example         `json:"examples,omitempty"`
}

type Example struct {
	Title string      `json:"title"`
	Task  TaskRequest `json:"task"`
}

type QuoteRequest struct {
	TaskRequest
	Count *int64 `json:"count,omitempty"`
}

type ComputePrice struct {
	Unit          string  `json:"unit"`
	ComputePerMin float64 `json:"compute_per_min"`
}

type QuoteSnapshot struct {
	ID        string       `json:"id"`
	ExpiresAt time.Time    `json:"expires_at"`
	MaxTasks  int64        `json:"max_tasks"`
	Price     ComputePrice `json:"price"`
}

type Quote struct {
	PriceMultiplier float64 `json:"price_multiplier,omitempty"`
	QuoteSnapshot
	Kind        string    `json:"kind"`
	KindVersion *string   `json:"kind_version,omitempty"`
	Mode        Mode      `json:"mode"`
	Resources   Resources `json:"resources"`
	StartNow    bool      `json:"start_now"`
}

type UsageRequest struct{ Since *time.Time }
type BudgetUsage struct {
	Shared        bool      `json:"shared,omitempty"`
	WalletID      string    `json:"wallet_id,omitempty"`
	Unit          string    `json:"unit"`
	Balance       float64   `json:"balance"`
	PostedBalance float64   `json:"posted_balance"`
	RunningCost   float64   `json:"running_cost"`
	Cap           float64   `json:"cap"`
	RefillAmount  float64   `json:"refill_amount"`
	RefillPeriodS int64     `json:"refill_period_s"`
	NextRefillAt  time.Time `json:"next_refill_at"`
	InDebt        bool      `json:"in_debt"`
	CanSubmit     bool      `json:"can_submit"`
}
type Usage struct {
	Budget  *BudgetUsage `json:"budget,omitempty"`
	Storage StorageUsage `json:"storage"`
	Cost    Cost         `json:"cost"`
	Tasks   TaskCounts   `json:"tasks"`
}

type StorageUsage struct {
	UsedBytes  int64 `json:"used_bytes"`
	QuotaBytes int64 `json:"quota_bytes"`
	DataBytes  int64 `json:"data_bytes"`
	TasksBytes int64 `json:"tasks_bytes"`
}

type Cost struct {
	Since   time.Time `json:"since"`
	Compute float64   `json:"compute"`
	Storage float64   `json:"storage"`
}

type TaskCounts struct {
	Queued  int64 `json:"queued"`
	Running int64 `json:"running"`
	Service int64 `json:"service"`
}
