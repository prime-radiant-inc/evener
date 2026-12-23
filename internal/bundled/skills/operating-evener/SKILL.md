---
name: operating-evener
description: Use when your human partner wants to set up, change, or troubleshoot scheduled jobs on an Evener hub.
---
# Operating Evener

Your human partner describes the outcome; you handle the file formats, defaults, and checks.

- Load the topic's reference before editing: `use_skill(skill_name="operating-evener", doc="references/schedules.md")` for scheduled jobs.
- Confirm which machine runs the hub. Its files live there, and a session on another host cannot edit them locally.
- Read the current file and keep every setting your partner did not ask to change.
- Settle anything only your partner knows, such as the time zone, the project, and what an unattended run may change.
- Run the reference's check command after each change and report what it says.
- Finish with what will happen, when it happens next, and how to stop it, in plain words.
