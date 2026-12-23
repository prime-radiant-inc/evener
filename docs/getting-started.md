# Your first task

Install Evener, connect a model, and have an agent fix a small bug that you check yourself. The practice project is disposable, so nothing you care about is at risk.

You need:

- A Mac with Apple silicon, or Linux on x64.
- Git, Python 3, and a terminal.
- On Linux, a working [bubblewrap](sandboxing.md#set-up-bubblewrap-on-linux). Evener uses it to keep the agent inside the practice project.
- A way to reach a model: an API key, a ChatGPT/Codex or GitHub Copilot subscription, or [Ollama](ollama.md) on your own hardware. Hosted models may cost money to use.

<a id="install-evener"></a>

## 1. Install Evener

```sh
curl -fsSL https://evener.org/install.sh | sh
```

The installer checks the download against its published SHA-256, puts `evener` in `~/.local/share/evener/bin`, and links it from `~/.local/bin`. Check that your shell can find it:

```sh
evener --version
```

If you see `command not found`, add `~/.local/bin` to your `PATH` and open a new terminal.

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

The **hub** is the small service behind the browser workspace. Start it, and leave the terminal open:

```sh
evener hub
```

It prints a private sign-in link:

```text
http://127.0.0.1:9180/auth/<token>
```

Open the link. It signs this browser in to your hub, so treat it like a password. After that, plain `http://127.0.0.1:9180` works. If you lose the link, run `evener hub login-url` in another terminal.

Only this computer can reach the hub. Closing the browser tab doesn't stop an agent. If the page won't open, see [troubleshooting](troubleshooting.md).

<a id="connect-a-provider-before-starting-work"></a>
<a id="connect-a-provider-in-new-session"></a>

## 3. Connect a model

Open **New session** and select **Connect provider**. If the button isn't there, Evener has already found a provider, such as a key in your environment. Use that one, or add another under **Settings → Providers & credentials**. Then pick the route that matches what you have:

- **An API key:** choose the provider, paste the key, and select **Save and test**.
- **A ChatGPT or Codex subscription:** choose **OpenAI Codex** and sign in.
- **A GitHub Copilot subscription:** choose **GitHub Copilot** and follow the device sign-in.
- **Your own server:** choose **Custom endpoint** and enter its API address.

The test saves your access and fetches the list of models. It doesn't send your task, and it doesn't check your quota or billing. When it passes, you return to **New session** with your draft intact.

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

The line before the failures is the project's full path. Copy it.

<a id="ask-evener-to-repair-it"></a>

## 5. Ask for the fix

Back in **New session**:

1. Open **Directory** (**Working directory** on a phone), paste the path, press Enter, and choose **Use this folder**.
2. Choose a model.
3. Open **Access** and select **Workspace write**. The agent can edit this project, plus temporary files and build caches.
4. Paste this task and select **Start**:

```text
Fix total_cents in receipt.py so each item's price is multiplied by its
quantity. Read README.md and check.py first. Run python3 check.py to reproduce
the bug, then make the smallest repair in receipt.py and rerun the check. Do not
change check.py or README.md. Do not commit. Report the diff and check result.
```

Watch for three things in the conversation: the check failing, one edit to `receipt.py`, and the check passing. Open any step to see its full output. If the agent wanders, type a correction and send it. You don't have to wait for it to finish.

## 6. Check it yourself

An agent's report can be wrong, so look at the result in your own terminal:

```sh
python3 check.py
git diff -- receipt.py
git diff --exit-code -- README.md check.py
git status --short
```

You want to see `PASS: 4 receipt cases`, a small change to `receipt.py`, and no output from the third command, which means the files you protected are untouched. Python may leave a `__pycache__` directory behind.

If the check fails, paste its output into the same session and ask for another try.

That's the loop: say what you want and how you'll check it, choose what the agent may touch, watch, then verify.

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

From here:

- [Daily work](daily-work.md) shows how to steer, answer, review and resume.
- [Access and sandboxing](sandboxing.md) helps you choose limits, especially for code you don't know.
- [How Evener works](concepts.md) explains what keeps running and where.

You can delete `evener-first-task` and `evener-docs` once the session has finished.

<a id="use-the-cli-instead"></a>

<details>
<summary>Do the same thing from the command line</summary>

The command line doesn't need the hub. From `evener-first-task`, with `provider/model` replaced by a model you have connected:

```sh
evener --model provider/model --timeout 2m --max-rounds 8 --sandbox workspace-write "$(cat <<'PROMPT'
Fix total_cents in receipt.py so each item's price is multiplied by its
quantity. Read README.md and check.py first. Run python3 check.py to reproduce
the bug, then make the smallest repair in receipt.py and rerun the check. Do not
change check.py or README.md. Do not commit. Report the diff and check result.
PROMPT
)"
```

The answer goes to stdout, and progress goes to stderr. An exit status of 0 means the run finished, so still do step 6. [Automation](automation.md) goes further.

</details>
