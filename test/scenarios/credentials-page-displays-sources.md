# Check which credential a provider instance uses

Verify the source shown in **Providers & credentials** before and
after saving a dummy key. The instance details distinguish the
effective credential from those it shadows.

## Pre-state

Use the installed frontend's fixtures to cover OAuth, missing
credentials, and the controls available for each authentication
method. No account or live OAuth flow is necessary.

```bash
(cd cmd/evener-hub/frontend && npm run test:unit -- /credentialLabels.test.ts /InstanceSheet.test.tsx /instanceDialogs.test.tsx)
```

For the browser check, follow [Use another provider](../../docs/developing-evener/agentic-testing.md#use-another-provider)
in a fresh shell with no personal credentials. Stop after
`e2e_isolate_home`, before starting the hub. In that same shell,
configure a dummy instance. Keep the loopback endpoint unused.
The test reads the credential source without asking a provider
to verify the key.

```bash
umask 077
export EVENER_SCENARIO_KEY=fixture-not-a-secret
export EVENER_OFFLINE=1
test "$HOME" = "$run/home"
test ! -e "$HOME/.config/evener/providers.toml"
cat > "$HOME/.config/evener/providers.toml" <<'TOML'
[providers.sourcecheck]
base = "openai-compatible"
base_url = "http://127.0.0.1:1/v1"
auth = "bearer"
api_key_env = ["EVENER_SCENARIO_KEY"]
TOML
```

Finish starting and verifying the disposable hub. Use a fresh
desktop browser profile with password saving disabled.

## Steps

1. [Sign in](../../docs/developing-evener/agentic-testing.md#authenticated-navigation)
   and open **Settings → Agent setup → Providers & credentials**.
   Select the local host if offered. Open `sourcecheck`. Check the
   destination before making any changes.
2. Find the `evener/instance/list` response for that host in the
   tab's AppWire frames. Match `result.instances` by `name`.
   Compare the row with the details sheet.
3. Select **Set key**. Check that **Set API key for sourcecheck**
   opens with a password field. Select **Cancel**. Verify that the
   source and available action stay the same.
4. Select **Set key** again. Enter only `local-test-dummy`, select
   **Save**, and wait for confirmation. Reload and open the instance
   again. Compare its listing and the credential layers.

## Expected

| Check | Before saving | After saving |
| --- | --- | --- |
| `activeSource` | `env:EVENER_SCENARIO_KEY` | `store` |
| Effective layer | Environment variable `EVENER_SCENARIO_KEY` | Stored API key |
| Shadowed layer | None | Environment variable `EVENER_SCENARIO_KEY` |
| Key action | Set key | Replace key |

The second listing also sets `hasStoredFile` and names the variable
in `shadowedEnvVar`. Fail if the effective or shadowed layer differs
from the listing, the listing exposes a key value, or Cancel stores
a credential.

For the [label fixtures](../../appwire-client/typescript/credentialLabels.ts),
check that an OAuth source includes the stored email only when
present. A missing required key reads **Not configured**. A keyless
instance with `auth: "none"` reads **No credentials required**.
An optional key has its own label. An instance's supported sign-in
methods determine which actions appear.

## Cleanup

Close the disposable profile. Follow the [hub cleanup recipe](../../docs/developing-evener/agentic-testing.md#cleanup-recipe)
in the owning shell. The dummy credential belongs only to this
fixture. Keep the token and raw frames private.
