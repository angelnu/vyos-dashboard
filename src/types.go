package main

import "time"

// The JSON contract of GET /api/status. The frontend reads exactly these
// fields; timestamps are RFC3339 in UTC.

// StatusResponse is the complete dashboard state.
type StatusResponse struct {
	GeneratedAt  time.Time `json:"generatedAt"`
	PollInterval string    `json:"pollInterval"`
	Ready        bool      `json:"ready"`

	// Uplinks are the configured uplinks in configuration order. The dashboard
	// uses their position to colour the active uplink consistently.
	Uplinks []Uplink `json:"uplinks"`

	ActiveWan      *WanState     `json:"activeWan"`
	LastSwitch     *SwitchEvent  `json:"lastSwitch"`
	History        []SwitchEvent `json:"history"`
	Clients        []ClientView  `json:"clients"`
	BytesAccounted bool          `json:"bytesAccounted"`
	Routers        []RouterView  `json:"routers"`
	Errors         []string      `json:"errors,omitempty"`
}

// WanState describes the default route currently in use. Name is the label of
// the uplink (the matching VYOS_UPLINKS label, the next-hop address itself when
// no uplinks are configured, or "unknown <ip>").
type WanState struct {
	Name            string `json:"name"`
	NextHop         string `json:"nextHop"`
	Router          string `json:"router"`
	Prefix          string `json:"prefix"`
	Interface       string `json:"interface"`
	Protocol        string `json:"protocol"`
	RouteAgeSeconds int64  `json:"routeAgeSeconds"`
	AgeKnown        bool   `json:"ageKnown"`
}

// SwitchEvent is one observed change of the active uplink. From is empty for the
// first observation after the dashboard started.
type SwitchEvent struct {
	Time    time.Time `json:"time"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Router  string    `json:"router"`
	NextHop string    `json:"nextHop"`
}

// RouterView is the per-router section of the status.
type RouterView struct {
	Name          string              `json:"name"`
	URL           string              `json:"url"`
	OK            bool                `json:"ok"`
	Error         string              `json:"error,omitempty"`
	Warnings      []string            `json:"warnings,omitempty"`
	Version       string              `json:"version"`
	Hostname      string              `json:"hostname"`
	Banner        string              `json:"banner"`
	Vrrp          string              `json:"vrrp"`
	VrrpInstances []map[string]string `json:"vrrpInstances,omitempty"`
	Wan           *WanState           `json:"wan"`
	Interfaces    []InterfaceView     `json:"interfaces"`
	Clients       []ClientView        `json:"clients"`
	Flows         int                 `json:"flows"`
	LastPoll      time.Time           `json:"lastPoll"`
}

// InterfaceView is one interface with its cumulative counters.
type InterfaceView struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	State       string `json:"state"`
	Description string `json:"description"`
	Up          bool   `json:"up"`
	RxBytes     int64  `json:"rxBytes"`
	TxBytes     int64  `json:"txBytes"`
	RxPackets   int64  `json:"rxPackets"`
	TxPackets   int64  `json:"txPackets"`
}

// ClientView is one connected client with its aggregated traffic.
type ClientView struct {
	IP           string       `json:"ip"`
	Hostname     string       `json:"hostname"`
	MAC          string       `json:"mac"`
	State        string       `json:"state"`
	Remaining    string       `json:"remaining"`
	LeaseExpiry  string       `json:"leaseExpiry"`
	Pool         string       `json:"pool"`
	Leased       bool         `json:"leased"`
	Flows        int          `json:"flows"`
	OrigBytes    int64        `json:"origBytes"`
	ReplyBytes   int64        `json:"replyBytes"`
	OrigPackets  int64        `json:"origPackets"`
	ReplyPackets int64        `json:"replyPackets"`
	Protocols    []ProtoCount `json:"protocols,omitempty"`
}

// ProtoCount is one entry of the per-client protocol breakdown.
type ProtoCount struct {
	Protocol string `json:"protocol"`
	Count    int    `json:"count"`
}

// historyFile is the on-disk format of the persisted failover history.
type historyFile struct {
	UpdatedAt  time.Time     `json:"updatedAt"`
	CurrentWan string        `json:"currentWan"`
	History    []SwitchEvent `json:"history"`
}
