# ScheduledCommitStatus controller

A `ScheduledCommitStatus` (SCS) is a promotion gate based on time windows. Each window is a cron expression (when
the window opens) and a duration (how long it stays open). *Allow* windows say when promotion is permitted.
*Exclude* windows (blackouts) say when it is forbidden, and they always win. For the proposed commit of each listed
environment, the gate reports `success` or `pending`.

All rules in `common.md` and the gate conventions of `commit-status.md` (GATE-*) apply. Schemas:
`specs/crds/promoter.argoproj.io_scheduledcommitstatuses.yaml`, `..._promotionstrategies.yaml`,
`..._commitstatuses.yaml`.

## Resources

| Resource | Access | Fields used |
| --- | --- | --- |
| ScheduledCommitStatus | read; write `status` | `spec.promotionStrategyRef.name`, `spec.key`, `spec.publishTo`, `spec.timezone`, `spec.allow[]`, `spec.exclude[]`, `spec.environments[].{branch,allow,exclude}` |
| PromotionStrategy | read only | `spec.gitRepositoryRef.name`, `spec.environments[].branch`, `status.environments[].branch`, `status.environments[].proposed.hydrated.sha` |
| CommitStatus | create, update, delete (only its own); read | GATE-* |
| ControllerConfiguration | read only | `spec.instanceID`, `spec.scheduledCommitStatus.workQueue.requeueDuration` |

A window is `{cron, duration, timezone?, description?}`. Its `description` is informational only and is not used.
`spec.timezone` defaults to `UTC`.

## Evaluation

To *evaluate* an SCS `S` in namespace `N`, with `now` = the current time (one value for the whole evaluation):

- **SCS-1** If `S` no longer exists, do nothing.
- **SCS-2** Check the instance ID (rule C-25). On drift the evaluation fails.
- **SCS-3** Read the PromotionStrategy (PS) named `spec.promotionStrategyRef.name` in `N`. The evaluation fails if
  the PS does not exist, or if rules C-21/C-22 hide it. The error description contains
  `referenced PromotionStrategy "<name>" not found`.
- **SCS-4** Every `spec.environments[].branch` MUST be the branch of some entry of `PS.spec.environments`. If one
  is not, the evaluation fails with `branches not found in PromotionStrategy "<PS name>": <b1>, <b2>`. The missing
  branches are listed in `spec.environments` order, joined by `, `. Nothing else changes: `status.environments`
  keeps its previous value.
- **SCS-5** Start a new, empty `status.environments`. Then, for each entry `E` of `spec.environments` in order,
  with branch `B`:
  1. Find the entry of `PS.status.environments` whose `branch` is `B`. If there is none, or its
     `proposed.hydrated.sha` is empty, skip `E`: no status entry, no CommitStatus, no error.
  2. Let `allow` = `spec.allow` followed by `E.allow`, and `exclude` = `spec.exclude` followed by `E.exclude`.
  3. Evaluate the windows (SCS-10) at `now`. If that fails, the evaluation fails. The error description contains
     `failed to evaluate windows for environment "<B>"` and the window error.
  4. Append `{branch: B, sha: proposed.hydrated.sha, phase, active, next}` to `status.environments`. `active` and
     `next` are each either a `{allow?, exclude?, transition?}` object or absent (SCS-10). Transition times are
     written in UTC.
  5. Write the child CommitStatus (GATE-2 to GATE-7). Use `key` = `spec.key`, `spec.sha` = `proposed.hydrated.sha`,
     `spec.phase` = `phase`, and `spec.description` = the message from SCS-10. Set no URL.
  6. Emit the phase-change Event (GATE-20). The previous phase is the `phase` of the entry for `B` in
     `S.status.environments` from before this evaluation.

  PS environments that are not listed in `spec.environments` get no CommitStatus.
- **SCS-6** Delete orphans (GATE-10), then apply child readiness (GATE-8). The evaluation succeeded. Write the
  status (rules C-30 to C-34).
- **SCS-7** If any step fails, the evaluation fails (rule C-31). Children already written stay.

## Window evaluation

- **SCS-10** The inputs are `allow`, `exclude`, the default zone `Z` = `spec.timezone`, and `now`. The outputs are
  `phase`, `message`, `active` and `next`.

  First, check each window `w`:
  - If `w.duration ≤ 0`, the error is `exclude cron "<cron>" has non-positive duration <d>` (or `allow cron …`).
    `<d>` is the duration in canonical form (rule C-61).
  - If the cron does not parse (SCS-20), the error is `invalid exclude cron "<cron>": <reason>` (or
    `invalid allow cron`).
  - The window's zone is `w.timezone` if it is non-empty, else `Z` (an empty zone means UTC). If the zone is not a
    known IANA zone name, the error is `invalid timezone "<zone>" for exclude cron "<cron>": <reason>` (or
    `for allow cron`).

  Windows are checked in list order, and the first error stops the evaluation. All exclusions are processed before
  any allow window.

  Definitions used below:
  - A window is *open* at `now` if there is a cron fire time `s`, in the window's zone, with
    `s ≤ now < s + duration`.
  - The window's *start* is the latest such `s`, and its *end* is `start + duration`.
  - `nextFire(w)` is the first fire time strictly after `now` (SCS-21), if there is one.

  Then:
  1. **Exclusions.** Look at each exclusion in order.
     - If it is open, remember it when no open exclusion is remembered yet, or when its end is strictly later than
       the remembered one's.
     - If it is not open and `nextFire` exists, add the candidate `{time: nextFire, exclude: cron}`.
  2. If an exclusion is open, call the remembered one `x`. Then:
     - `phase` = `pending`;
     - `message` = `Promotion blocked by exclusion window (cron: <x.cron>)`;
     - `active` and `next` are both `{exclude: x.cron, transition: x.end}`.

     Stop.
  3. **No allow windows.** If `allow` is empty:
     - `phase` = `success`;
     - `message` = `Promotion allowed (no active exclusion)`;
     - `active` is absent;
     - `next` is the earliest candidate as `{exclude: cron, transition: time}`, or absent if there are no
       candidates.

     Stop.
  4. **Allows.** Look at each allow window in order.
     - If it is open, remember it when no open allow is remembered yet, or when its end is strictly later. Also add
       the candidate `{time: end, allow: cron}`.
     - If it is not open and `nextFire` exists, remember it as the *nearest start* when none is remembered yet, or
       when its `nextFire` is strictly earlier.
  5. If an allow window is open, call the remembered one `a`. Then:
     - `phase` = `success`;
     - `message` = `Promotion allowed (inside window: cron <a.cron>)`;
     - `active` = `{allow: a.cron, transition: a.end}`;
     - `next` = the earliest candidate. The candidates here are exclusion starts and open-allow ends.

     Stop.
  6. Otherwise:
     - `phase` = `pending`;
     - `message` = `Promotion blocked (outside all allow windows)`;
     - `active` is absent;
     - add the nearest start, if there is one, as the candidate `{time, allow: cron}`;
     - `next` = the earliest candidate, or absent.

  The *earliest candidate* is the one with the smallest time. On a tie it is the one added first. When a candidate
  becomes `next`, exactly one of `allow`/`exclude` is set (the cron of the window it came from), and `transition`
  is its time.
- **SCS-11** To find an open window's start, look at fire times after `now − duration`, at most
  `min(⌊duration in minutes⌋ + 1, 525600)` of them. A 5-field cron fires at most once a minute, so this limit is
  never reached. For all valid input, the start is therefore the latest fire time in `(now − duration, now]`.

## Cron expressions

- **SCS-20** *Syntax.* A cron expression has an optional zone prefix, then exactly five fields separated by white
  space:

  | Field | Range |
  | --- | --- |
  | minute | 0–59 |
  | hour | 0–23 |
  | day of month | 1–31 |
  | month | 1–12, or `JAN`–`DEC` |
  | day of week | 0–6, or `SUN`–`SAT`; 0 = Sunday. **7 is not allowed.** |

  - Names are case-insensitive.
  - Each field is a comma-separated list of items. An item is `*` or `?` (the whole range), `a` (a single value),
    or `a-b` (a range with `a ≤ b`). Any item may be followed by `/n`, a step with `n ≥ 1`.
  - `a/n` means `a-max/n`, and `*/n` means `min-max/n`.
  - These are parse errors: a value outside the field's range, `a > b`, step 0, more than one `-` or `/`, an
    unknown name, and the wrong number of fields.
  - Descriptors such as `@daily` and `@every 1h` are parse errors.
  - If the expression starts with `CRON_TZ=<zone> ` or `TZ=<zone> `, that zone applies to the expression and
    overrides the window's zone. An unknown zone here is a parse error.
*Checks the CRD makes.* The API server rejects, before the program sees them: a cron expression shorter than 9
characters (`minLength: 9`), and a ScheduledCommitStatus with an environment that has no allow or exclude window of
its own while `spec.allow` and `spec.exclude` are both empty (message `each environment must have at least one allow
or exclude window, either per-environment or global`; when a list is absent the API server may report a CEL
evaluation error instead). So every environment the program evaluates has at least one window.

- **SCS-21** *Matching.* A time `t` matches when all of these hold, taking `t` in the expression's zone as a whole
  minute at second 0:
  - its minute, hour and month are in their fields' sets;
  - its day matches. If the day-of-month field or the day-of-week field is *unrestricted*, both must match (AND).
    Otherwise, either one may match (OR).

  A field is *unrestricted* if one of its items is `*` or `?` with no step or with step 1. So `*/2` and `1-31` are
  both restricted. Example: `0 0 1 * MON` fires on the 1st of the month and on every Monday.

  `nextFire(t)` is the earliest matching time strictly after `t`, counted in whole seconds: the search starts at `t`
  rounded down to the second, plus one second. If nothing matches within five years after `t`, there is no next
  fire.
- **SCS-22** *Daylight saving.* Fire times are wall-clock times in the zone.
  - A wall-clock time that does not exist (spring forward) is skipped. For example, `30 2 * * *` in
    `America/New_York` does not fire on the day the clocks jump from 2:00 to 3:00.
  - A wall-clock time that occurs twice (fall back) fires twice. For example, `30 1 * * *` fires at 01:30 EDT and
    again at 01:30 EST.

## When to evaluate

- **SCS-30** Evaluate an SCS soon after it is created, and after each change to its `metadata.generation`.
- **SCS-31** Evaluate the SCSs that reference a PS (GATE-40) when any of these happens:
  - the PS is created or deleted;
  - its `metadata.generation` changes;
  - the number of entries in its `status.environments` changes;
  - any environment's `status.environments[].proposed.hydrated` changes.
- **SCS-32** After a successful evaluation, let `t` be the earliest `transition` among all `active` and `next`
  objects in the new `status.environments`.
  - If there is such a `t`, evaluate again `max(t − now, 0) + 1s` later. That is at least 1 second from now, and
    no later than 1 second after `t`.
  - Otherwise, evaluate again after the ControllerConfiguration's current
    `spec.scheduledCommitStatus.workQueue.requeueDuration`, or after 1 hour if that cannot be read.

  The controller MAY evaluate more often.
- **SCS-33** After a failed evaluation, retry as rule C-35 says.

## Events

- **SCS-40** The controller emits `CommitStatusPhaseChanged` (GATE-20), `OrphanedCommitStatusDeleted` (GATE-10),
  and the Ready transition Event of rule C-42.

## Examples

| Windows | Result |
| --- | --- |
| allow `* * * * *` for 24h | `success`; `active.allow` = `* * * * *`; `active.transition` = the start of the current minute + 24h |
| exclude `0 0 29 2 *` for 1h (not open now), no allow windows | `success`, `Promotion allowed (no active exclusion)`; `next.exclude` = `0 0 29 2 *` at the next 29 February |
| allow `* * * * *` for 24h, and exclude `* * * * *` for 1h | `pending`; `active.exclude` = `* * * * *` |
| allow `0 9 * * 1-5` for 8h, now Saturday 10:00 | `pending`, `Promotion blocked (outside all allow windows)`; `next.allow` = `0 9 * * 1-5` at Monday 09:00 |
