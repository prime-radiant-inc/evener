# Ask for a decision

Check the project and the conversation first. Finish work that can
proceed without the answer. If your partner has to choose among
concrete options and you have `ask_user`, put the decision in a form.
For a free-form reply or an action such as testing a device, use
`next="send_and_await_answer"` if your result tool offers it.

## Give the choices meaning

Explain what each choice changes. Give each question a short,
distinct header so your partner can tell the answers apart later.
For example, use these arguments with `ask_user`.

```json
{
  "intent": "Choosing a database for the prototype",
  "questions": [
    {
      "header": "Database",
      "question": "Which database should the prototype use?",
      "why": "The choice changes the setup steps and the tests we can run.",
      "options": [
        {"label": "SQLite", "description": "Runs locally without a server.", "recommended": true},
        {"label": "Postgres", "description": "Tests the production database features. Requires a server."}
      ]
    }
  ]
}
```

Send one to four questions per call. Give each two to five options
with distinct labels and a `description`. Put your recommendation
first and mark at most one per question. Set `multi_select` only
when choices can go together.

The web form adds **Something else…** for a written answer. Leave
that option out of your list. The form has no button to delegate
the choice or accept `if_unanswered`. A fallback needs an explicit
reply. Silence grants no permission.

Batch related questions into one round. In a native session, a
pending question ends the turn after that round. A message in the
same round can explain the decision. If you use an ACP harness,
yield through the harness after asking. Leave credentials out of
the form and the reply. Ask your partner to sign in through the
service.

## Check what your partner said

A successful call confirms posting. Look for the next reply. It can
be prose or a numbered `[answers]` message.

```text
[answers]
1. [Database] → "Postgres" — note: "Use the test server only"
```

Read the full answer, including any note that qualifies or overrides
a choice. Here the partner chose Postgres and limited the work to a
test server. If they skip a routine choice or leave it to you, use
your judgment and name the assumption. Leave any action requiring
explicit permission on hold.

If you work as a delegate, report the decision you need to the parent
agent. If you relay an answer as a Manager, read `references/managers.md`
and check the entire pending set before sending. A partial reply can
clear more questions than it mentions.
