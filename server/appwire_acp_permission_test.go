package server

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestACPPermissionReadAndReply(t *testing.T) {
	s := NewServer(ServerConfig{})
	allowHumanActorProof(s)
	setAppIdentity(t, s, "local", "root")
	client := newTask2SubscribedClient(t, s, "human", "local:root")
	ctx := context.Background()
	const ref = "local:root"
	card := appwire.ACPPermission{RequestID: "boot-a.5", Title: "Access report", Options: []appwire.ACPPermissionOption{{OptionID: "one-use.17", Name: "This time", Kind: "allow_once"}, {OptionID: "reject!", Name: "Decline", Kind: "reject_once"}}}
	s.SetACPPermissions([]appwire.ACPPermission{card})
	check := func(want []appwire.ACPPermission) {
		t.Helper()
		n := awaitTask2Notification(t, client, appwire.NotifyEvenerACPPermissionsChanged)
		var change appwire.ACPPermissionsChangedParams
		if err := json.Unmarshal(n.Params, &change); err != nil {
			t.Fatal(err)
		}
		if change.ThreadID != "root" || change.Ref != ref || !reflect.DeepEqual(change.Permissions, want) {
			t.Fatalf("change: %+v want %v", change, want)
		}
		var read appwire.ThreadReadResponse
		if err := client.Request(ctx, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref}, &read); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(read.Thread.Evener.PendingACPPermissions, want) {
			t.Fatalf("snapshot %+v want %+v", read.Thread.Evener.PendingACPPermissions, want)
		}
		var list appwire.ThreadListResponse
		if err := client.Request(ctx, appwire.MethodThreadList, appwire.ThreadListParams{IncludeSubagents: true, StatusOnly: true}, &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Data) != 1 || list.Data[0].Evener.Ref != ref || !reflect.DeepEqual(list.Data[0].Evener.PendingACPPermissions, want) || len(list.Data[0].Evener.PendingEscalations) != 0 {
			t.Fatalf("owner status list did not separate ACP permissions from native escalations: %+v", list.Data)
		}
	}
	check([]appwire.ACPPermission{card})
	var got [][2]string
	s.SetACPPermissionResolver(func(request, option string) error {
		got = append(got, [2]string{request, option})
		s.SetACPPermissions(nil)
		return nil
	})
	proof := &appwire.SessionActorProof{Actor: appwire.SessionActor{Kind: "human"}}
	params := appwire.ACPPermissionResolveParams{ActorProof: proof, Ref: ref, RequestID: card.RequestID, OptionID: card.Options[1].OptionID}
	for _, bad := range []appwire.ACPPermissionResolveParams{
		{ActorProof: proof, Ref: "local:child", RequestID: params.RequestID, OptionID: params.OptionID},
		{ActorProof: proof, RequestID: params.RequestID, OptionID: params.OptionID},
		{ActorProof: proof, Ref: ref, RequestID: params.RequestID, OptionID: "unoffered"},
		{ActorProof: proof, Ref: ref, RequestID: "old-boot.5", OptionID: params.OptionID},
		{Ref: ref, RequestID: card.RequestID, OptionID: card.Options[1].OptionID},
	} {
		if err := client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, bad, nil); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if _, err := s.handleAppACPPermissionResolve(withSessionActor(ctx, schema.SessionActor{Kind: "manager", ManagerRef: "local:child"}), params); err == nil {
		t.Fatal("manager decided human permission")
	}
	if err := client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, params, nil); err != nil {
		t.Fatal(err)
	}
	check(nil)
	if err := client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, params, nil); err == nil {
		t.Fatal("replayed choice")
	}
	if !reflect.DeepEqual(got, [][2]string{{card.RequestID, params.OptionID}}) {
		t.Fatalf("resolver received %v", got)
	}
}

func TestACPPermissionRejectsManagerMetadata(t *testing.T) {
	s := NewServer(ServerConfig{})
	allowHumanActorProof(s)
	setAppIdentity(t, s, "local", "root")
	client := newTask2SubscribedClient(t, s, "human", "local:root")
	s.SetACPPermissions([]appwire.ACPPermission{{RequestID: "req", Options: []appwire.ACPPermissionOption{{OptionID: "yes"}}}})
	s.SetACPPermissionResolver(func(string, string) error { return nil })
	err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, map[string]any{"ref": "local:root", "requestId": "req", "optionId": "yes", "actorProof": map[string]any{"callerRef": "local:child", "actor": map[string]string{"kind": "manager", "managerRef": "local:child"}}}, nil)
	if err == nil {
		t.Fatal("accepted manager metadata at the human endpoint")
	}
}

func TestACPPermissionDoesNotFollowReplacedWorker(t *testing.T) {
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", "old")
	s.SetACPPermissions([]appwire.ACPPermission{{RequestID: "old-request"}})
	setAppIdentity(t, s, "local", "new")
	if got := s.appThread().Evener.PendingACPPermissions; len(got) != 0 {
		t.Fatalf("new thread received %v", got)
	}
}
