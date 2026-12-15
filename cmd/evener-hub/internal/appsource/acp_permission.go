package appsource

import (
	"context"

	"primeradiant.com/evener/appwire"
)

// ACPPermissionSource sends a human choice to the live worker serving the ref.
type ACPPermissionSource interface {
	ResolveACPPermission(context.Context, appwire.ACPPermissionResolveParams) error
}

func requireHumanPermissionCaller(ctx context.Context) error {
	if caller, _ := ctx.Value(managerInputCallerKey{}).(string); caller != "" {
		return appwire.InvalidRequest("a Manager cannot decide ACP permissions")
	}
	return nil
}

func (s *LocalDaemonSource) ResolveACPPermission(ctx context.Context, p appwire.ACPPermissionResolveParams) error {
	if err := requireHumanPermissionCaller(ctx); err != nil {
		return err
	}
	entry, err := s.entryForRef(p.Ref, "")
	if err != nil {
		return err
	}
	return s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetHumanProof(ctx, entry)
		if err != nil {
			return err
		}
		p.ActorProof = proof
		return client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, p, nil)
	})
}

func (s *RemoteHubSource) ResolveACPPermission(ctx context.Context, p appwire.ACPPermissionResolveParams) error {
	if err := requireHumanPermissionCaller(ctx); err != nil {
		return err
	}
	ref, err := s.toRemoteRef(p.Ref, "")
	if err != nil {
		return err
	}
	p.Ref = ref.String()
	return s.call(ctx, appwire.MethodEvenerACPPermissionResolve, p, nil)
}
