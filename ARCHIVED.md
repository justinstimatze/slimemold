# Why slimemold is archived

Slimemold flags claims a conversation accepted without checking, ranked by how much
other reasoning depends on them. In December 2026 it was tested against the tool that
replaced it, and it didn't add enough to keep.

## Evidence before the test

- **The first result (April 2026):** slimemold scored 15/16 against 8/16 for no tool. It was
  one 7-turn script, scored by the author, and plain CLAUDE.md instructions also corrected
  the model in that run.
- **The delivery eval (June 2026):** both arms scored 1.00, so it showed no difference. Its
  prompts restated the claim, so it measured the wrong thing
  ([design notes](cmd/delivery-eval/DESIGN.md)).
- **The document-audit focus (PR #102, December 2026):** never compared with a plain
  "find the unsupported claims" prompt.

## The test

[tote](https://github.com/justinstimatze/tote) is a Stop hook that checks each sentence of
Claude's reply against the transcript and sends back guesses stated as fact. Both tools
ran on the same sessions in three projects, from November 19 to December 12, 2026.

- **Candidates:** slimemold's claims that were unsourced, unchallenged and had 3 or more
  dependents, top 15 per project: 34 in all.
- **tote's coverage:** it flagged 10 of them, partly flagged 5 and missed 19. Two of the
  misses weren't claims (a system notice and a commit-trailer instruction), leaving 17.
- **Scoring:** each of the 17 was checked against later commits, findings notes and
  transcripts, and scored by whether it turned out wrong and whether that mattered.
- **The bar, set before scoring:** keep slimemold if 3 or more were wrong and mattered.

## Result

- **Wrong and mattered: 1.** A claim that a newly offered alias caused wrong choices, so it
  was removed. The alias wasn't new, removing it made things worse, and it was put back.
- **Wrong, didn't matter: 1.** A batch report's counts were off by about 5%. Nothing
  depended on them.
- **Not wrong: 14. Unknown: 1.**

One is below the bar of three. Slimemold's own claims were mostly correct reports of
finished work, and its basis labels often marked measured results as "vibes".

## Limits

- **Small sample:** 34 candidates from three projects.
- **Scorer:** Claude scored the claims, because the author lacked the context, and every
  verdict cites a commit or a later turn.
- **Missing transcripts:** seven claims' original sessions had already been deleted, so
  their verdicts rest on commits and notes.
- **User claims:** tote only checks the assistant's replies. Slimemold could flag the
  user's own premises, but of 5 user-speaker candidates at least 3 weren't the user's words.

## What would reopen it

A dated record, from outside a chat, of a slimemold finding changing a real decision that
tote and a plain prompt would have missed. A reopen means rerunning this test, not building.
