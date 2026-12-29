package model

import (
	pb "github.com/r0n9/nodekeep/proto"
)

const (
	_ = iota
	TaskTypeHTTPGET
	TaskTypeICMPPing
	TaskTypeTCPPing
	TaskTypeCommand
	// TaskTypeHeartbeat 仅用于 RequestTask 长连接保活，不落库也不触发上报。
	TaskTypeHeartbeat
)

type Monitor struct {
	Common
	Name   string
	Type   uint8
	Target string
}

func (m *Monitor) PB() *pb.Task {
	return &pb.Task{
		Id:   m.ID,
		Type: uint64(m.Type),
		Data: m.Target,
	}
}
