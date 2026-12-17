package server

import (
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

func TestQueuedGoalWakeAfterChange(t *testing.T) {
	for _, tc := range []struct{ name, replacement string }{{"clear", ""}, {"replace", "OBJECTIVE_B_93a6"}} {
		t.Run(tc.name, func(t *testing.T) {
			const old = "OBJECTIVE_A_91d7"
			sess, script, _, state := newScriptedSession(t)
			ps := bridgeParitySession(t, sess, state)
			defer ps.close(t)
			sess.SetKickFunc(func(s string) { ps.srv.SubmitContinuation(sess.ID(), s) })
			if started, err := sess.SetGoal(t.Context(), old); err != nil || !started {
				t.Fatalf("initial kick: %t, %v", started, err)
			}
			if tc.replacement == "" {
				if err := sess.ClearGoal(); err != nil {
					t.Fatal(err)
				}
			} else if _, err := sess.SetGoal(t.Context(), tc.replacement); err != nil {
				t.Fatal(err)
			}
			msg := <-ps.srv.InputCh()
			if msg.SessionID != sess.ID() {
				t.Fatal("session changed")
			}
			script.script(func(req llm.Request) (llm.Response, error) {
				users := strings.Join(userTexts(req), "\n")
				if tc.replacement == "" {
					t.Errorf("worker ran after clear, carries old objective: %t", strings.Contains(users, old))
					return parityCommunicate("end", "result", true), nil
				}
				if strings.Contains(users, old) || !strings.Contains(users, tc.replacement) {
					t.Errorf("worker input: old=%t new=%t", strings.Contains(users, old), strings.Contains(users, tc.replacement))
				}
				return parityResponse(parityCall("finish", "update_goal", map[string]any{"status": "complete"})), nil
			}, step(parityCommunicate("report", "result", true)))
			if _, err := sess.ProcessInputKind(t.Context(), msg.Text, nil, msg.Kind); err != nil {
				t.Fatal(err)
			}
			wantRemaining := 2
			if tc.replacement != "" {
				wantRemaining = 0
			}
			if script.remaining() != wantRemaining {
				t.Fatalf("script steps remaining = %d, want %d", script.remaining(), wantRemaining)
			}
		})
	}
}
