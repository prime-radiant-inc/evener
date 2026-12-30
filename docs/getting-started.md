# Your first task

Install Evener, connect a model, and have an agent fix a small bug that you check yourself, all in a disposable practice project.

You need:

- A Mac with Apple silicon, or Linux on x64.
- Git, Python 3, and a terminal.
- On Linux, a working [bubblewrap](sandboxing.md#set-up-bubblewrap-on-linux). Evener uses it to limit what the agent can change.
- A way to reach a model: an API key, a ChatGPT/Codex or GitHub Copilot subscription, or [Ollama](ollama.md) on your own hardware. Hosted models may cost money to use.

<a id="install-evener"></a>

## 1. Install Evener

```sh
curl -fsSL https://evener.org/install.sh | sh
```

The installer verifies the download's SHA-256, puts `evener` in `~/.local/share/evener/bin`, and links it from `~/.local/bin`. Check that your shell finds it:

```sh
evener --version
```

If you see `command not found`, run `export PATH="$HOME/.local/bin:$PATH"` in this terminal and try again. Add the same line to your shell's startup file to keep it for new terminals.

<details>
<summary>Read the script first, or install a different build</summary>

Download the script, read it, then run it:

```sh
curl -fsSL https://evener.org/install.sh -o evener-install.sh
less evener-install.sh
sh evener-install.sh
```

By default you get the latest release. These docs follow the main branch, so a release can be slightly behind them. For the newest build from main, set `EVENER_INSTALL_VERSION=snapshot`:

```sh
EVENER_INSTALL_VERSION=snapshot sh evener-install.sh
```

`EVENER_INSTALL_VERSION` also accepts a release tag. On other platforms, [build from source](developing-evener/README.md).

</details>

## 2. Start the hub

The **hub** serves the browser workspace. Start it, and leave the terminal open:

```sh
evener hub
```

It prints a private sign-in link:

```text
http://127.0.0.1:9180/auth/code/<code>
```

Open it and press **Sign in**. The link works once, signs in one browser, and lasts ten minutes, so keep it private until you use it. After that, `http://127.0.0.1:9180` works in that browser. For another browser, or if the link has expired, run `~/.local/bin/evener hub login-url` in another terminal while the hub is running to print a fresh private link.

Only this computer can reach the hub at its default address. Closing the browser tab doesn't stop an agent. If the page won't open, see [troubleshooting](troubleshooting.md).

<a id="connect-a-provider-before-starting-work"></a>
<a id="connect-a-provider-in-new-session"></a>

## 3. Connect a model

This exercise uses Evener's own agent and its **Workspace write** sandbox. If you want to use Claude Code or Google Antigravity instead, follow [External harnesses](external-harnesses.md). Those agents use their own sign-ins and run outside Evener's sandbox. Antigravity requires an eligible Google account.

Open **New session** and select **Connect provider**. If the button isn't there, Evener has already found a provider, such as a key in your environment. Use that one, or add another under **Settings → Providers & credentials**. Then pick the route that matches what you have:

- **An API key:** choose the provider, paste the key, and select **Save and test**.
- **A ChatGPT or Codex subscription:** choose **OpenAI Codex** and sign in.
- **A GitHub Copilot subscription:** choose **GitHub Copilot** and follow the device sign-in.
- **Your own server:** choose **Custom endpoint** and enter its API address.

The test saves your access and fetches the model list. It doesn't check your quota or billing.

Keys are stored in `~/.config/evener/credentials.toml`, readable only by you. [Connect a model](connecting-a-provider.md) covers every route, including machines without a browser.

<a id="optional-disposable-exercise"></a>
<a id="prepare-the-example"></a>

## 4. Make the practice project

The project is a receipt calculator that ignores quantities, plus a check that catches the bug. In a new terminal, go to a directory that has no `evener-docs` or `evener-first-task` in it, and run this as one block. It stops without changing anything if either name is taken.

```sh
[ ! -e evener-docs ] && [ ! -L evener-docs ] &&
[ ! -e evener-first-task ] && [ ! -L evener-first-task ] &&
mkdir evener-docs evener-first-task &&
git clone --depth 1 https://github.com/prime-radiant-inc/evener.git evener-docs &&
cp evener-docs/docs/examples/first-task/README.md evener-first-task/ &&
cp evener-docs/docs/examples/first-task/receipt.py evener-first-task/ &&
cp evener-docs/docs/examples/first-task/check.py evener-first-task/ &&
cd evener-first-task &&
git init &&
git add README.md receipt.py check.py &&
git -c user.name='Tutorial' -c user.email='tutorial@example.invalid' commit -m 'Add first-task fixture' &&
pwd &&
python3 check.py
```

The last line fails, and it should:

```text
FAIL: quantity: expected 750, got 250
FAIL: mixed: expected 490, got 205
FAIL: zero quantity: expected 100, got 1049
```

Copy the full path ending in `evener-first-task` just above the failures. You'll send the task in that folder in step 5.

<a id="ask-evener-to-repair-it"></a>

## 5. Ask for the fix

Back in **New session**:

1. Open **Directory** (**Working directory** on a phone), paste the `evener-first-task` path from step 4, press Enter, and choose **Use this folder**. Check that **Directory** shows that path before you start.
2. Choose a model.
3. Open **Access** and select **Workspace write**. The agent can edit this project, plus temporary files and build caches.
4. Paste this task and select **Start**, or press Cmd+Enter on macOS or Ctrl+Enter:

```text
Fix total_cents in receipt.py so each item's price is multiplied by its
quantity. Read README.md and check.py first. Run python3 check.py to reproduce
the bug, then make the smallest repair in receipt.py and rerun the check. Do not
change check.py or README.md. Do not commit. Report the diff and check result.
```

Watch for three things in the conversation: the check failing, one edit to `receipt.py`, and the check passing. Open any step to see its full output. If the agent wanders, type a correction and select **Steer**. You don't have to wait for it to finish.

## 6. Check it yourself

An agent's report can be wrong, so check in your own terminal:

```sh
python3 check.py
git diff -- receipt.py
git diff --exit-code -- README.md check.py
git status --short
```

You want `PASS: 4 receipt cases`, a small change to `receipt.py`, and no output from the third command, which means your protected files are untouched. Python may leave a `__pycache__` directory behind.

If the check fails, paste its output into the same session and ask for another try.

<a id="move-to-your-own-project"></a>

## Now try your own project

Pick something small, with a clean Git tree and a check you already trust. This shape works well:

```text
Fix <one specific problem>. First run <your check> to reproduce it.
You may change <files or area>. Do not change <files or area>.
Make the smallest repair, rerun <your check>, and report the changed files
and the actual result. Do not commit.
```

The words tell the model what you want. The **Access** setting is what limits it, so set both.

Next, [daily work](daily-work.md) shows how to steer, answer, review and resume. Before working on code you don't know, choose limits with [sandboxing](sandboxing.md).

You can delete `evener-first-task` and `evener-docs` once the session has finished.

<a id="use-the-cli-instead"></a>

<details>
<summary>Do the same thing from the command line</summary>

The command line doesn't need the hub. From inside `evener-first-task`, put Evener on this terminal's path and list your connections:

```sh
export PATH="$HOME/.local/bin:$PATH"
evener providers list
```

Run `evener models list --provider <instance>` with a name from that list. Replace `provider/model` below with a model from that connection:

```sh
prompt="Fix total_cents in receipt.py so each item's price is multiplied by its
quantity. Read README.md and check.py first. Run python3 check.py to reproduce
the bug, then make the smallest repair in receipt.py and rerun the check. Do not
change check.py or README.md. Do not commit. Report the diff and check result."
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox workspace-write "$prompt"
```

The answer goes to stdout and progress to stderr. Exit status 0 only means the run finished, so still do step 6. See [automation](automation.md).

</details>
