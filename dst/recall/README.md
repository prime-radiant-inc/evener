# Cases that no run can reach

The code around these fixes has changed since. Taking them out changes nothing that a
person, a client or a file could show, so the simulator cannot find them. A change to
the code named here can make them reachable again.

- `2998`: the list of fallback models is only written when a session starts and when a
  change of the model takes effect. A change that is picked during a turn waits until no
  request of the turn is under way (`applyQueuedModelSwitches`), so the list that a
  request reads after its own model failed is the one it began with.
- `5d5c21e8`: a helper is only brought back by its parent, which hands it its task.
  `evener run` and `evener serve` refuse to resume one by itself
  (`refuseBareDelegateResume`), before the code of the fix, and a fork of a helper is not a
  helper.
