package ompview

import omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

type WorkSnapshot struct {
	Revision       uint64             `json:"revision"`
	Goal           *omprpc.Goal       `json:"goal"`
	Todos          []omprpc.TodoPhase `json:"todos"`
	AutoCompaction bool               `json:"autoCompaction"`
}

type WorkStatus struct {
	Revision   uint64                  `json:"revision"`
	Compacting bool                    `json:"compacting"`
	Retry      *WorkRetry              `json:"retry,omitempty"`
	AutoRetry  *bool                   `json:"autoRetry,omitempty"`
	CacheMode  omprpc.CacheWarmingMode `json:"cacheMode,omitempty"`
}

type WorkRetry struct {
	Attempt     int64 `json:"attempt"`
	MaxAttempts int64 `json:"maxAttempts"`
}

type WorkGoalCreate struct {
	Objective   string `json:"objective"`
	TokenBudget *int64 `json:"tokenBudget,omitempty"`
}

type WorkGoalTarget struct {
	ID string `json:"id"`
}

type WorkTodoTarget struct {
	Phase   string `json:"phase"`
	Content string `json:"content"`
}

type WorkTodoStatus struct {
	WorkTodoTarget
	Status omprpc.TodoStatus `json:"status"`
}

type WorkCompact struct {
	Instructions string `json:"instructions,omitempty"`
}

type WorkToggle struct {
	Enabled *bool `json:"enabled"`
}

type WorkCacheMode struct {
	Mode omprpc.CacheWarmingMode `json:"mode"`
}
