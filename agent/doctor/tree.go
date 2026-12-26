package doctor

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

const maxTreeDepth = 50

// TreeNode is one session in the session tree. Edge records how this node is
// linked to its parent ("delegate" or "observer"); it is empty for the root.
type TreeNode struct {
	SessionID     string         `json:"session_id"`
	Name          string         `json:"name,omitempty"`
	TranscriptRef string         `json:"transcript_ref,omitempty"`
	AgentType     string         `json:"agent_type,omitempty"`
	Status        string         `json:"status,omitempty"`
	Edge          string         `json:"edge,omitempty"`
	Note          string         `json:"note,omitempty"`
	Failures      []StateFailure `json:"failures,omitempty"`
	Children      []TreeNode     `json:"children,omitempty"`
}

// TreeOpts narrows a session-tree walk.
type TreeOpts struct {
	Depth     int  // max depth; <=0 or >maxTreeDepth means maxTreeDepth
	Observers bool // include observer edges (worker -> observer), not just delegates
}

// Tree resolves the selector and walks the session tree: stable delegate edges,
// possibly crossing buckets via each child's transcript ref, and
// — with Observers — observer edges (from the worker's SessionMeta.ObservedBy).
// A cancelled ctx stops the walk and returns its error with no partial tree.
func Tree(ctx context.Context, stateBase, selector string, opts TreeOpts) (TreeNode, error) {
	buckets, stateRoot, err := resolveBuckets(stateBase)
	if err != nil {
		return TreeNode{}, err
	}
	locate := func(selector string) (Paths, error) {
		return locateInBuckets(buckets, stateRoot, selector)
	}
	paths, err := locate(selector)
	if err != nil {
		return TreeNode{}, err
	}
	depth := opts.Depth
	if depth <= 0 || depth > maxTreeDepth {
		depth = maxTreeDepth
	}
	visited := map[string]bool{}
	root := TreeNode{SessionID: paths.SessionID, TranscriptRef: paths.TranscriptRef}
	node, err := expandNode(ctx, locate, root, paths, opts, depth, visited, delegateCache{})
	if err != nil {
		// A cancelled walk is the operation stopping, not a partial tree the
		// caller could read anything from.
		return TreeNode{}, err
	}
	return node, nil
}

func expandNode(ctx context.Context, locate func(string) (Paths, error), node TreeNode, paths Paths, opts TreeOpts, depthRemaining int, visited map[string]bool, delegates delegateCache) (TreeNode, error) {
	if err := ctx.Err(); err != nil {
		return node, err
	}
	if visited[paths.SessionID] {
		node.Note = "already shown (cycle)"
		return node, nil
	}
	visited[paths.SessionID] = true

	failures, err := legacyDelegateFailuresBounded(ctx, paths.JobsPath)
	if err != nil {
		// A cancelled read or sandbox denial stops the walk rather than
		// recording a node that could not be read.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return node, ctxErr
		}
		if _, denied := sandbox.AsDenied(err); denied {
			return node, err
		}
		node.Note = "jobs unreadable: " + err.Error()
		return node, nil
	}
	node.Failures = failures
	_, stable, diagnostics, err := delegates.get(ctx, paths)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return node, ctxErr
		}
		if _, denied := sandbox.AsDenied(err); denied {
			return node, err
		}
		node.Note = "delegates unreadable: " + err.Error()
		return node, nil
	}
	if len(diagnostics) != 0 {
		node.Note = strings.Join(diagnostics, "; ")
	}

	children, err := delegateChildren(ctx, locate, paths.SessionID, stable, opts, depthRemaining, visited, delegates)
	if err != nil {
		return node, err
	}
	node.Children = append(node.Children, children...)
	if opts.Observers {
		node.Children = append(node.Children, observerChildren(locate, paths)...)
	}
	return node, nil
}

func delegateChildren(ctx context.Context, locate func(string) (Paths, error), ownerSessionID string, state delegatestore.State, opts TreeOpts, depthRemaining int, visited map[string]bool, delegates delegateCache) ([]TreeNode, error) {
	rows := projectDoctorDelegates(nil, ownerSessionID, state)
	children := make([]TreeNode, 0, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		child := TreeNode{
			SessionID: row.ChildSessionID, TranscriptRef: "",
			Name: row.Name, AgentType: row.AgentType, Status: row.Phase, Edge: "delegate",
		}
		childSelector := strings.TrimSpace(row.TranscriptRef)
		if childSelector == "" {
			childSelector = row.ChildSessionID
		}
		childPaths, err := locate(childSelector)
		if err != nil {
			child.Note = withDelegateReason("transcript not found", row.NotResumableReason)
			children = append(children, child)
			continue
		}
		child.TranscriptRef = childPaths.TranscriptRef
		if depthRemaining > 1 {
			child, err = expandNode(ctx, locate, child, childPaths, opts, depthRemaining-1, visited, delegates)
			if err != nil {
				return nil, err
			}
		} else {
			child.Note, err = stableDepthLimitNote(ctx, childPaths, delegates)
			if err != nil {
				return nil, err
			}
		}
		child.Note = withDelegateReason(child.Note, row.NotResumableReason)
		children = append(children, child)
	}
	return children, nil
}

func withDelegateReason(existing, reason string) string {
	if reason == "" {
		return existing
	}
	if existing == "" {
		return reason
	}
	return reason + "; " + existing
}

func stableDepthLimitNote(ctx context.Context, paths Paths, delegates delegateCache) (string, error) {
	_, state, _, err := delegates.get(ctx, paths)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if _, denied := sandbox.AsDenied(err); denied {
			return "", err
		}
		return "", nil
	}
	if len(projectDoctorDelegates(nil, paths.SessionID, state)) != 0 {
		return "depth limit (children not expanded)", nil
	}
	return "", nil
}

func observerChildren(locate func(string) (Paths, error), paths Paths) []TreeNode {
	meta, err := schema.LoadSessionMeta(paths.BucketDir, paths.SessionID)
	if err != nil || len(meta.ObservedBy) == 0 {
		return nil
	}
	observers := append([]string(nil), meta.ObservedBy...)
	slices.Sort(observers)
	nodes := make([]TreeNode, 0, len(observers))
	for _, obs := range observers {
		node := TreeNode{SessionID: obs, Edge: "observer"}
		if op, err := locate(obs); err == nil {
			node.TranscriptRef = op.TranscriptRef
		} else {
			node.Note = "transcript not found"
		}
		nodes = append(nodes, node)
	}
	return nodes
}

// RenderTree renders a session tree as an indented outline. Each node shows
// SID (agent_type) status -> transcript_ref so you can pivot into
// evener-doctor transcript <ref>.
func RenderTree(root TreeNode) string {
	var b strings.Builder
	renderTreeNode(&b, root, "", true)
	return b.String()
}

func renderTreeNode(b *strings.Builder, n TreeNode, prefix string, isRoot bool) {
	label := n.SessionID
	if n.Name != "" {
		label += " " + n.Name
	}
	if n.AgentType != "" {
		label += " (" + n.AgentType + ")"
	}
	if n.Edge != "" {
		label = n.Edge + " " + label
	}
	if n.Status != "" {
		label += " " + n.Status
	}
	if n.TranscriptRef != "" {
		label += " → " + n.TranscriptRef
	}
	if n.Note != "" {
		label += "  [" + n.Note + "]"
	}
	if isRoot {
		fmt.Fprintf(b, "%s\n", label)
	} else {
		fmt.Fprintf(b, "%s%s\n", prefix, label)
	}
	childPrefix := prefix + "  "
	if isRoot {
		childPrefix = "  "
	}
	for _, c := range n.Children {
		renderTreeNode(b, c, childPrefix, false)
	}
}
