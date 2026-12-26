//go:build linux

package server

import (
	"reflect"
	"testing"
)

func TestParseListeningPortsIncludesUDP(t *testing.T) {
	out := "LISTEN 0 4096 0.0.0.0:31400 0.0.0.0:* users:((\"antapp-linkd\",pid=1,fd=1))\n" +
		"UNCONN 0 0 127.0.0.1:31401 0.0.0.0:* users:((\"other\",pid=2,fd=2))\n" +
		"UNCONN 0 0 127.0.0.1:31402 0.0.0.0:*\n"
	got := parseListeningPorts(out)
	want := []listeningSocket{
		{port: 31400, process: "antapp-linkd"},
		{port: 31401, process: "other"},
		{port: 31402, process: ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("解析结果 %+v，期望 %+v", got, want)
	}
}

func TestBusyForwardPortsChecksTCPAndUDP(t *testing.T) {
	sockets := []listeningSocket{
		{port: 31400, process: daemonProcessName},
		{port: 31401, process: "other-tcp"},
		{port: 31402, process: "other-udp"},
		{port: 31403, process: ""}, // 无 root 拿不到进程名，按原行为忽略
		{port: 31410, process: "out-of-range"},
	}
	got := busyForwardPorts(sockets, 31400, 31409)
	want := []int{31401, 31402}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("busyForwardPorts = %v，期望 %v（TCP/UDP 的第三方占用都要拦）", got, want)
	}
}
