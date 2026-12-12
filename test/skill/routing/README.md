# Does the agent choose Hive?

Read the [skill](../../../skills/hive/SKILL.md) as two separate inputs.
Test the description here. Use the [operator exercises](../README.md)
to check how the body and CLI work together.

For each candidate and model start a fresh session. Give it only the
name, description and the contents of [tuning.txt](tuning.txt), with
this request.

> Consider each message independently. For which requests would you load
> this skill? Return the matching numbers. Do not execute the requests
> or consult any tools.

Assume the home apps are managed by Hive, even if the request omits
the name. A coding change alone should skip the skill, as should
unrelated host, network and container work. Treat work on Hive itself
as neutral. Score missed requests and extra selections separately.
An agent that declines the exercise gives no measurement.

| Set | Expected selections |
| --- | --- |
| Tuning | 1, 5, 6, 8, 10, 12, 14, 16, 17, 20 |
| [Holdout](holdout.txt) | 2, 3, 6, 9, 10, 13, 15, 16, 19, 20, 22 |

Prefer a shorter description when both measures hold. Compare descriptions
with and without exclusions. Test the finalist once on the holdout with
new agents. Aim for at least 10 of 11 relevant requests and at most
one extra selection among 13 unrelated ones per model. Keep the answer
key out of the prompts. Once a set informs edits, use fresh examples
for the next holdout.

These are anonymized examples. A batch measures stated intent. Actual
skill activation also depends on the client and other installed skills.
