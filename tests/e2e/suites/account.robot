*** Settings ***
Documentation       The account setup (Steps 1.1-1.8 but web search): apply, plan, drift, bedrock-admin block,
...                 doctor, models, export, central reporting (fleet init, apply, the daily Lambda report,
...                 fleet report, by month, fleet show, fleet groups: a reader), a second setup in the same account (setups lists both), a setup sharing
...                 another's cost export, and uninstall. The run's setup has
...                 its own id (e2e<hex>) and is removed at the end, with its bucket.
Resource            ../resources/common.resource
Suite Setup         Start Account Run
Suite Teardown      Tear Down If Set Up
Test Tags           account


*** Test Cases ***
Apply Creates The Account Setup
    [Documentation]    Suite Setup applied the setup; every account-level name carries the id.
    Bucket Should Exist
    Cost Export Should Exist
    Deny Policy Should Exist
    Pause Topic Should Exist
    Role Should Exist    ${N}[lambda_role]
    Role Should Exist    ${N}[scheduler_role]
    Lambda Should Exist
    ${env_id}=    Lambda Setting    BEDROCK_ID
    Should Be Equal    ${env_id}    ${ID}
    Schedule Should Exist
    ${daily}=    Daily Schedule Exists
    Should Be True    ${daily}    the daily schedule runs without report: too
    ${p}=    Plan
    ${allowed}=    Allowed Models
    FOR    ${m}    IN    @{allowed}
        Plan Op Should Be    ${p}    model ${m}    ok
    END
    ${tag}=    Plan Item    ${p}    cost allocation tag iamPrincipal/owner
    IF    $tag["op"] == "info" and "can't check" in $tag["status"]
        Should Contain    ${tag}[warnings][0]    management account
    ELSE IF    $tag["status"].startswith("active (")
        Log    not readable from this account, active by evidence: ${tag}[status]
    ELSE
        Cost Allocation Tag Should Be Active
    END

Second Apply Changes Nothing
    ${p}=    Plan
    Plan Should Have No Changes    ${p}
    ${a}=    Apply    rc=any
    Should Be Empty    ${a.json}[applied]    second apply changed: ${a.json}[applied]

Plan Names Exactly The Missing Piece
    Delete Monthly Schedule
    ${p}=    Plan    rc=2
    ${pending}=    Pending Targets    ${p}
    Should Be Equal    ${pending}    ${{ ["schedule " + $N["schedule"]] }}
    Plan Op Should Be    ${p}    schedule ${N}[schedule]    create
    ${out}=    Admin    plan    rc=2
    Should Contain    ${out}    + 1.4 schedule ${N}[schedule]
    Apply    rc=any
    Schedule Should Exist

Doctor Names The Missing Piece
    Delete Monthly Schedule
    ${d}=    Admin    doctor    --json    rc=2
    ${bad}=    Evaluate    [c["name"] for c in $d["checks"] if not c["ok"]]
    Should Contain    ${bad}    Step 1.4 schedule ${N}[schedule]
    Apply    rc=any
    Schedule Should Exist

Doctor Passes
    ${d}=    Admin    doctor    --json    rc=any
    ${bad}=    Evaluate    [c["name"] for c in $d["checks"] if not c["ok"] and c["name"] != "cost export data"]
    Should Be Empty    ${bad}    doctor failed: ${d}
    # Step 1.6 never fails doctor when the tag can't be read: ok, or a warning to ask the org admin.
    ${tag}=    Evaluate    next(c for c in $d["checks"] if c["name"].startswith("Step 1.6 "))
    Should Be True    $tag["ok"]    ${tag}
    IF    $tag.get("warn")
        Should Contain    ${tag}[fix]    management account
    END
    ${names}=    Evaluate    [c["name"] for c in $d["checks"]]
    Should Contain    ${names}    credentials
    Should Contain    ${names}    permissions

Models Shows Where Allowed Models Send Requests
    [Documentation]    models reads each allowed profile's regions from AWS; only allowed rows get them.
    ${rows}=    Admin    models    --filter    claude    --json
    ${listed}=    Evaluate    [r for r in $rows if r["id"] in $MODELS]
    Should Not Be Empty    ${listed}    no inference profile of ${MODELS} in the list
    FOR    ${row}    IN    @{listed}
        Should Be Equal    ${row}[users]    allowed
        IF    $row["id"].startswith("global.")
            Should Be Equal    ${row}[regions]    ${{["any"]}}
        ELSE
            Should Contain    ${row}[regions]    ${REGION}
        END
    END
    ${other}=    Evaluate    [r["id"] for r in $rows if r["users"] != "allowed" and r.get("regions")]
    Should Be Empty    ${other}

Drift Is Shown By Plan And Fixed By Apply
    Change Lambda Setting Directly
    ${p}=    Plan    rc=2
    ${i}=    Plan Op Should Be    ${p}    Lambda ${N}[lambda]    update
    Should Contain    ${i}[details]    settings changed outside the file
    Apply    rc=any
    ${prefix}=    Lambda Setting    SNAPSHOT_PREFIX
    Should Not Contain    ${prefix}    e2e-drift
    ${p}=    Plan
    Plan Op Should Be    ${p}    Lambda ${N}[lambda]    ok

Block Status Reads The Permission Sets
    [Documentation]    block status reads the account's SSO roles: each --admin-permission-set present is
    ...    exempt, and BLOCK_TEST_PERMISSION_SET (given the deny once by an org admin) carries it. block
    ...    policy writes the file for the org admin. block apply needs Organizations rights: not tested.
    ${all}=    Admin    block    status    --json
    ${names}=    Evaluate    [p["name"] for p in $all["permission_sets"]]
    # The admin sets and one more of the account's own, so at least two present sets are exempt.
    ${other}=    Evaluate    [n for n in $names if n not in ($ADMIN_PERMISSION_SET, "AWSAdministratorAccess", $BLOCK_TEST_PERMISSION_SET)][:1]
    ${sets}=    Evaluate    list(dict.fromkeys([$ADMIN_PERMISSION_SET, "AWSAdministratorAccess"] + $other))
    ${flags}=    Evaluate    [a for s in $sets for a in ("--admin-permission-set", s)]
    Admin    block    policy    @{flags}
    ${path}=    Block Policy File Should Exist
    ${text}=    Get File    ${path}
    FOR    ${set}    IN    @{sets}
        Should Contain    ${text}    AWSReservedSSO_${set}_*
    END
    ${s}=    Admin    block    status    @{flags}    --json
    Should Be Equal    ${s}[account]    ${ACCOUNT}
    Should Be Equal    ${s}[admin_permission_sets]    ${sets}
    ${deny}=    Evaluate    {p["name"]: p["deny"] for p in $s["permission_sets"]}
    ${exempt}=    Evaluate    [n for n, d in $deny.items() if d == "exempt"]
    ${present}=    Evaluate    [n for n in $sets if n in $names]
    Should Not Be Empty    ${present}    no exempt set has an SSO role: ${names}
    Lists Should Be Equal    ${exempt}    ${present}    ignore_order=True
    ${bad}=    Evaluate    {n: d for n, d in $deny.items() if d not in ("yes", "no", "exempt")}
    Should Be Empty    ${bad}    ${deny}
    IF    $BLOCK_TEST_PERMISSION_SET
        Should Be Equal    ${deny}[${BLOCK_TEST_PERMISSION_SET}]    yes
    END

Block Policy Refuses To Lock Every Admin Out
    [Documentation]    None of the exempt sets has an SSO role in the account: nothing is written.
    ${r}=    Admin    block    policy    --admin-permission-set    NoSuchSet    -o    nosuch-policy.json
    ...    rc=any    output=result
    Should Not Be Equal As Integers    ${r.rc}    0
    Should Contain    ${r.stderr}    none of the exempt permission sets (NoSuchSet) have an SSO role
    Should Not Contain    ${r.stdout}    nosuch-policy.json

Export Then Plan Shows No Changes
    ${models}=    Evaluate    [a for m in $MODELS for a in ("--model", m)]
    ${yaml}=    Admin    export    --id    ${ID}    --region    ${REGION}    --product    ${PRODUCT}    @{models}
    ...    config=none
    ${f}=    Write Raw Config    ${yaml}    exported.yaml
    ${p}=    Admin    plan    --json    config=${f}    rc=any
    Plan Should Have No Changes    ${p}

Fleet Init Creates The Central Report Bucket
    [Documentation]    --accounts, so the run needs no AWS Organizations permission.
    Fleet    init    --bucket    ${N}[report_bucket]    --region    ${REGION}    --accounts    ${ACCOUNT}
    ...    --yes    config=none
    ${out}=    Fleet    init    --bucket    ${N}[report_bucket]    --region    ${REGION}
    ...    --accounts    ${ACCOUNT}    --dry-run    config=none
    Should Contain    ${out}    No changes

Fleet Finds The Tagged Bucket Without --bucket
    [Documentation]    Lists and reads the tags of every bucket in the account. With -f the run's file
    ...    gives the region the admin profile lacks. Another run's report bucket in the same account
    ...    makes the choice ambiguous; then the error must list this one.
    ${r}=    Fleet    init    --accounts    ${ACCOUNT}    --dry-run    rc=any    output=result
    Should Contain    ${r.stdout}${r.stderr}    ${N}[report_bucket]
    IF    ${r.rc} == 0    Should Contain    ${r.stdout}    No changes

Fleet Init Refuses The Setup's Cost Export Bucket
    ${r}=    Fleet    init    --bucket    ${N}[bucket]    --region    ${REGION}    --accounts    ${ACCOUNT}
    ...    --dry-run    config=none    rc=any    output=result
    Should Not Be Equal As Integers    ${r.rc}    0

Apply Sends The Central Report
    Set Config    report.bucket    ${N}[report_bucket]
    Set Config    report.region    ${REGION}
    ${r}=    Apply
    ${report}=    Central Report
    Should Be Equal    ${report}[status]    active
    Should Be Equal    ${report}[source]    apply
    Should Be Equal    ${report}[id]    ${ID}
    # include_emails is on by default: the report lists each onboarded user.
    Should Be True    ${report}[include_emails]
    Report Lists Its Users    ${report}
    # apply records its STS caller role in admin_roles and in the Lambda's REPORT_SETUP.
    ${admin_roles}=    Evaluate    $report.get("admin_roles") or []
    Should Not Be Empty    ${admin_roles}    apply report lacks admin_roles: ${report}
    ${raw_setup}=    Lambda Setting    REPORT_SETUP
    ${env_setup}=    Evaluate    json.loads($raw_setup)    json
    Should Be Equal    ${env_setup}[admin_roles]    ${admin_roles}
    # Read-only doctor central-report checks: config/lambda/role ok; upload warns before first daily run.
    ${d}=    Admin    doctor    --json    rc=any
    ${by_name}=    Evaluate    {c["name"]: c for c in $d["checks"]}
    FOR    ${chk}    IN    central report config    central report lambda    central report role
        Dictionary Should Contain Key    ${by_name}    ${chk}
        Should Be True    $by_name[$chk]["ok"] and not $by_name[$chk].get("warn")    ${by_name}[${chk}]
    END
    Dictionary Should Contain Key    ${by_name}    central report upload
    Should Be True    $by_name["central report upload"]["ok"]    ${by_name}[central report upload]
    Plan Should Show No Changes

The Lambda Sends The Daily Report And Usage
    Invoke Daily Lambda
    ${report}=    Central Report
    Should Be Equal    ${report}[source]    lambda
    Should Be Equal    ${report}[status]    active
    Report Lists Its Users    ${report}
    ${admin_roles}=    Evaluate    $report.get("admin_roles") or []
    Should Not Be Empty    ${admin_roles}    daily Lambda dropped admin_roles: ${report}
    ${u}=    Central Usage
    Should Be Equal    ${u}[month]    ${report}[month]
    Wait Until Keyword Succeeds    45 s    5 s    Doctor Upload Check Should Show Last Upload

Daily Report Carries Config Snapshot, Baseline Models And User Overrides
    [Documentation]    Covers upgrading a setup whose Lambda role policy lacks ReadConfigSnapshot:
    ...    re-applying updates the IAM policy, writes bedrock-admin/snapshots/config.json with no
    ...    warning, and invoking the daily Lambda produces a central report with baseline_models,
    ...    config (yaml + applied_at), and per-user overrides on people[].
    Strip Lambda Policy Statement    ReadConfigSnapshot
    Add User    ov    limit_usd=5    pause_at_percent=90    alert_at_percent=[50, 75]
    ${p}=    Plan    rc=2
    Plan Op Should Be    ${p}    Lambda role ${N}[lambda_role]    update
    ${r}=    Apply
    Should Not Contain    ${r.stdout}${r.stderr}    config snapshot not saved
    ${pol}=    Role Policy Text    ${N}[lambda_role]    monthly-unpause
    Should Contain    ${pol}    ReadConfigSnapshot
    Should Contain    ${pol}    bedrock-admin/snapshots/config.json
    S3 Object Should Exist    bedrock-admin/snapshots/config.json
    ${ov_email}=    User Email    ov
    # IAM inline policy updates can take a few seconds to propagate to the Lambda role.
    Wait Until Keyword Succeeds    30 s    5 s    Daily Report Should Include Config Snapshot And Overrides    ${ov_email}
    [Teardown]    Run Keywords    Remove User    ov    AND    Apply    rc=any

Fleet Report Shows The Setup
    ${f}=    Fleet    report    --bucket    ${N}[report_bucket]    --region    ${REGION}    --json
    ...    config=none
    ${mine}=    Evaluate    [r for r in $f["reports"] if r["account"] == $ACCOUNT and r["id"] == $ID]
    Length Should Be    ${mine}    1
    Should Be Equal    ${mine}[0][product]    ${PRODUCT}
    Should Not Contain    ${f}    problems
    ${p}=    Fleet    report    --bucket    ${N}[report_bucket]    --region    ${REGION}    --by    product
    ...    --json    config=none
    Should Contain    ${p}[setups]    ${ACCOUNT}/${ID}
    # The month view reads the usage files the daily Lambda wrote to the run's own report bucket.
    ${m}=    Fleet    report    --bucket    ${N}[report_bucket]    --region    ${REGION}    --by    month
    ...    --months    1    --json    config=none
    Length Should Be    ${m}[months]    1
    Should Be Equal As Integers    ${m}[months][0][setups]    1
    Should Be True    ${m}[months][0][partial]
    ${d}=    Fleet    show    ${ACCOUNT}/${ID}    --bucket    ${N}[report_bucket]    --region    ${REGION}
    ...    --json    config=none
    Should Be Equal    ${d}[report][id]    ${ID}
    Should Be True    ${d}[stats][has_usage]

Fleet Init --events Sends The Bucket's Events To A Queue
    Fleet    init    --bucket    ${N}[report_bucket]    --region    ${REGION}    --accounts    ${ACCOUNT}
    ...    --events    --yes    config=none
    Report Events Queue Should Exist
    # Without the flag, fleet init keeps the queue.
    ${out}=    Fleet    init    --bucket    ${N}[report_bucket]    --region    ${REGION}
    ...    --accounts    ${ACCOUNT}    --dry-run    config=none
    Should Contain    ${out}    No changes

The Web App Finds The Queue And Shows A New Report
    [Documentation]    bedrock-fleet-web finds the queue by its tag; a report written now reaches the app
    ...    by its S3 event, well before the 30 s pull interval it would fall back to.
    # S3 drops a new queue's first events for a few minutes; the app's hourly re-sync covers them.
    Wait Until Report Events Arrive
    Start Fleet Web
    Wait Until Keyword Succeeds    2 min    5 s    Fleet Web Mode Should Be    event
    # Ready doesn't wait for the first sync: a replica serves what the database holds.
    Wait Until Keyword Succeeds    1 min    3 s    Fleet Web Should List    ${ID}
    ${csv}=    Fleet Web Page    /setups?format=csv
    Should Contain    ${csv}    ${ID}
    ${dash}=    Fleet Web Page    /api/dashboard
    ${dash}=    Evaluate    json.loads($dash)    json
    ${ids}=    Evaluate    [s["report"]["id"] for s in $dash["setups"]]
    Should Contain    ${ids}    ${ID}
    ${key}=    Put Other Report    ${RUN}w
    Set Suite Variable    ${WEB_KEY}    ${key}
    Wait Until Keyword Succeeds    1 min    3 s    Fleet Web Should List    ${RUN}w

The Web App Falls Back To Pull Without The Queue
    Fleet    init    --bucket    ${N}[report_bucket]    --region    ${REGION}    --accounts    ${ACCOUNT}
    ...    --events\=false    --yes    config=none
    Report Events Queue Should Not Exist
    Wait Until Keyword Succeeds    3 min    5 s    Fleet Web Mode Should Be    pull
    Delete Central Object    ${WEB_KEY}
    Wait Until Keyword Succeeds    2 min    5 s    Fleet Web Should Not List    ${RUN}w
    [Teardown]    Stop Fleet Web

Setup Admin Signs In Via Bedrock-Admin Web Login
    [Documentation]    Without dev sign-in, bedrock-admin web login authenticates via AWS STS and opens
    ...    the setup view granted by apply's admin_roles, showing only this setup.
    ${key}=    Put Other Report    ${RUN}w2
    ${base}=    Start Fleet Web    dev_role=${False}
    Wait Until Keyword Succeeds    1 min    5 s    Setup Admin Web Login Should Scope To Setup    ${base}    ${ID}    ${RUN}w2
    ${prof}=    Fleet Web User Page    /profile
    Should Contain    ${prof}    Setup admin (from apply)
    [Teardown]    Run Keywords    Stop Fleet Web
    ...    AND    Delete Central Object    ${key}

Fleet Group Add Creates The Access Point
    [Documentation]    A group of the run's setup only, read by a role of its own. Another setup of the
    ...    account (a copy of the report under another id) stays outside the group.
    ${other}=    Put Other Report    ${RUN}x
    Set Suite Variable    ${OTHER_KEY}    ${other}
    ${reader}=    Create Fleet Role    reader
    ${r}=    Fleet    group    add    ${RUN}    --member    ${ACCOUNT}/${ID}    --reader    ${reader}
    ...    --bucket    ${N}[report_bucket]    --region    ${REGION}    --yes    config=none    output=result
    Should Contain    ${r.stdout}${r.stderr}    bedrock-fleet group use arn:aws:s3:${REGION}:${ACCOUNT}:accesspoint/bedrock-${RUN}
    ${g}=    Fleet    group    show    ${RUN}    --bucket    ${N}[report_bucket]    --region    ${REGION}
    ...    --json    config=none
    Should Be Equal    ${g}[members]    ${{ [$ACCOUNT + "/" + $ID] }}
    Set Suite Variable    ${GROUP_AP}    ${g}[access_point]
    ${again}=    Fleet    group    add    ${RUN}    --member    ${ACCOUNT}/${ID}
    ...    --bucket    ${N}[report_bucket]    --region    ${REGION}    --dry-run    config=none
    Should Contain    ${again}    No changes
    ${init}=    Fleet    init    --bucket    ${N}[report_bucket]    --region    ${REGION}
    ...    --accounts    ${ACCOUNT}    --dry-run    config=none
    Should Contain    ${init}    No changes
    ${byg}=    Fleet    report    --bucket    ${N}[report_bucket]    --region    ${REGION}    --by    group
    ...    --json    config=none
    ${row}=    Evaluate    [x for x in $byg["groups"] if x["group"] == $RUN][0]
    Should Be Equal As Integers    ${row}[setups]    1

The Group's Reader Reads Only The Group
    Allow Group Reader    ${GROUP_AP}
    ${use}=    Fleet As    reader    group    use    ${GROUP_AP}
    Should Contain    ${use}    Saved group ${RUN}
    ${f}=    Fleet As    reader    report    --json
    ${keys}=    Evaluate    sorted(r["account"] + "/" + r["id"] for r in $f["reports"])
    Should Be Equal    ${keys}    ${{ [$ACCOUNT + "/" + $ID] }}
    ${p}=    Fleet As    reader    report    --by    product    --json
    Should Contain    ${p}[setups]    ${ACCOUNT}/${ID}
    ${d}=    Fleet As    reader    show    ${ACCOUNT}/${ID}    --json
    Should Be Equal    ${d}[report][id]    ${ID}
    ${l}=    Fleet As    reader    group    list    --json
    Should Be True    ${l}[saved][0][readable]

The Group's Reader Is Denied Outside The Group
    Read Through Access Point Should Be Denied    reader    ${GROUP_AP}    ${OTHER_KEY}
    ${r}=    Fleet As    reader    report    --bucket    ${N}[report_bucket]    --region    ${REGION}
    ...    --group    ${RUN}x    rc=any    output=result
    Should Not Be Equal As Integers    ${r.rc}    0
    ${w}=    Fleet As    reader    group    add    ${RUN}    --member    ${ACCOUNT}
    ...    --bucket    ${N}[report_bucket]    --region    ${REGION}    --yes    rc=any    output=result
    Should Not Be Equal As Integers    ${w.rc}    0

Fleet Group Remove Deletes The Access Point
    Fleet    group    remove    ${RUN}    --bucket    ${N}[report_bucket]    --region    ${REGION}    --yes
    ...    config=none
    ${l}=    Fleet    group    list    --bucket    ${N}[report_bucket]    --region    ${REGION}    --json
    ...    config=none
    ${names}=    Evaluate    [g["name"] for g in $l.get("groups", [])]
    Should Not Contain    ${names}    ${RUN}
    ${gone}=    Fleet As    reader    group    list    --json
    Should Not Be True    ${gone}[saved][0][readable]

Export Keeps The Report Settings
    ${yaml}=    Admin    export    --id    ${ID}    --region    ${REGION}    --product    ${PRODUCT}    config=none
    Should Contain    ${yaml}    ${N}[report_bucket]

Turning The Report Off Keeps The Daily Schedule
    Unset Config    report
    Apply
    ${env}=    Lambda Setting    REPORT_SETUP
    Should Be True    not $env
    ${exists}=    Daily Schedule Exists
    Should Be True    ${exists}
    Plan Should Show No Changes
    Set Config    report.bucket    ${N}[report_bucket]
    Set Config    report.region    ${REGION}
    Apply

Roles Without An Id Are Left Alone
    ${role}=    Create Unmanaged Role    y
    ${p}=    Plan
    ${email}=    User Email    y
    ${i}=    Plan Op Should Be    ${p}    ${email}    info
    Should Be Equal    ${i}[status]    not managed (role ${role} has no bedrock-admin:id tag)
    Apply    rc=any
    Role Should Exist    ${role}
    [Teardown]    Delete Role    ${role}

Uninstall Refuses While Users Remain
    Add User    a
    Apply    rc=any
    ${r}=    Admin    uninstall    --yes    rc=1    output=result
    Should Contain    ${r.stderr}    personal roles remain
    Lambda Should Exist
    [Teardown]    Run Keywords    Set Users    AND    Apply    rc=any

A Second Setup In The Same Account Is Separate
    [Documentation]    Another id in the same account gets its own resources and personal roles. One person
    ...    can be a user of both. Each setup's plan, Lambda and uninstall only touch their own id.
    ${other}=    Set Variable    ${ID}b
    ${f}=    Write Config With Id    ${other}    x
    Add User    x
    Apply
    Admin    apply    --yes    config=${f}    rc=any
    Deny Policy Should Exist    ${other}
    Lambda Should Exist    ${other}
    Schedule Should Exist    ${other}
    Cost Export Should Exist    ${other}
    Bucket Should Exist    ${other}
    ${r1}=    Role Of    x
    ${r2}=    Role Of    x    ${other}
    Role Tag Should Be    ${r1}    bedrock-admin:id    ${ID}
    Role Tag Should Be    ${r2}    bedrock-admin:id    ${other}
    ${b2}=    Budget Of    x    ${other}
    Budget Limit Should Be    ${b2}    1
    ${roles}=    Personal Roles
    Should Be Equal    ${roles}    ${{ [$r1] }}
    Plan Should Show No Changes
    ${s}=    Admin    setups    --json
    Should Be Equal    ${s}[account]    ${ACCOUNT}
    Should Be Equal    ${s}[current]    ${ID}
    ${mine}=    Evaluate    {x["id"]: x for x in $s["setups"] if x["id"] in ($ID, $other)}
    Should Be Equal As Integers    ${mine}[${other}][users]    1
    Should Be True    ${mine}[${ID}][users] >= 1
    Should Not Be True    ${mine}[${ID}][idle] or ${mine}[${other}][idle]
    Should Be True    ${mine}[${other}][limit_usd] == 1
    # Without a file it lists the profile's account the same way, with no current id.
    ${s}=    Admin    setups    --json    config=none
    Should Not Contain    ${s}    current
    ${ids}=    Evaluate    [x["id"] for x in $s["setups"]]
    Should Contain    ${ids}    ${ID}
    Should Contain    ${ids}    ${other}
    ${r}=    Admin    export    --region    ${REGION}    config=none    rc=1    output=result
    Should Contain    ${r.stderr}    pass --id
    ${result}=    Invoke Monthly Lambda
    ${roles}=    Evaluate    [u["role"] for u in $result["snapshot"]["users"]]
    Should Be Equal    ${roles}    ${{ [$r1] }}
    Admin    uninstall    --yes    --delete-data    config=${f}    rc=1
    Write Config With Id    ${other}    name=${other}.yaml
    Admin    apply    --yes    config=${f}
    Admin    uninstall    --yes    --delete-data    config=${f}
    Lambda Should Not Exist    ${other}
    Deny Policy Should Not Exist    ${other}
    Bucket Should Not Exist    ${other}
    Role Should Not Exist    ${r2}
    Lambda Should Exist
    Role Should Exist    ${r1}
    Plan Should Show No Changes
    [Teardown]    Run Keywords    Remove User    x    AND    Apply    rc=any
    ...    AND    Write Config With Id    ${other}    name=${other}.yaml
    ...    AND    Admin    apply    --yes    config=${f}    rc=any
    ...    AND    Admin    uninstall    --yes    --delete-data    config=${f}    rc=any

Move Replaces Another Setup
    [Documentation]    move --from offboards the other id's users and uninstalls it, leaving this id alone,
    ...    and marks the other id's central report moved.
    ${old}=    Set Variable    ${ID}m
    ${f}=    Write Config With Id    ${old}    x
    Admin    apply    --yes    config=${f}
    ${r_old}=    Role Of    x    ${old}
    Role Should Exist    ${r_old}
    Add User    x
    Apply
    ${r_new}=    Role Of    x
    Admin    move    --from    ${old}    --yes    --delete-data
    Role Should Not Exist    ${r_old}
    ${b_old}=    Budget Of    x    ${old}
    Budget Should Not Exist    ${b_old}
    Lambda Should Not Exist    ${old}
    Deny Policy Should Not Exist    ${old}
    Cost Export Should Not Exist    ${old}
    Bucket Should Not Exist    ${old}
    Role Should Exist    ${r_new}
    Lambda Should Exist
    ${report}=    Central Report    ${old}
    Should Be Equal    ${report}[status]    moved
    Should Be Equal    ${report}[source]    move
    Should Be Equal    ${report}[moved_to]    ${ID}
    Plan Should Show No Changes
    [Teardown]    Run Keywords    Remove User    x    AND    Apply    rc=any
    ...    AND    Run Keyword If Test Failed    Admin    move    --from    ${old}    --yes    --delete-data    rc=any

A New Setup Can Share Another's Cost Export
    [Documentation]    With cost_export.shared_with, a setup reads the owner's export and bucket and makes
    ...    neither. `bedrock-admin setups` lists the sharer under the owner (`read by <sharer>`).
    ...    Uninstalling the owner re-checks readers at apply time, keeps the export and bucket for the
    ...    sharer, and hands it the id tag; the sharer's own uninstall --delete-data then removes them.
    ${owner}=    Set Variable    ${ID}o
    ${sharer}=    Set Variable    ${ID}s
    ${fo}=    Write Config With Id    ${owner}
    ${fs}=    Write Config With Id    ${sharer}    shared_with=${owner}
    Admin    apply    --yes    config=${fo}
    Admin    apply    --yes    config=${fs}
    Lambda Should Exist    ${sharer}
    Cost Export Should Not Exist    ${sharer}
    Bucket Should Not Exist    ${sharer}
    ${setups}=    Admin    setups    config=${fo}
    Should Contain    ${setups}    read by ${sharer}
    ${p}=    Admin    plan    --json    config=${fs}
    Plan Should Have No Changes    ${p}
    ${status}=    Evaluate    " ".join(str(i.get("status", "")) for i in $p["items"])
    Should Contain    ${status}    shared with ${owner}
    Admin    uninstall    --yes    --delete-data    config=${fo}
    Lambda Should Not Exist    ${owner}
    Cost Export Should Exist    ${owner}
    Bucket Should Exist    ${owner}
    Cost Export Id Tag Should Be    ${owner}    ${sharer}
    Bucket Id Tag Should Be    ${owner}    ${sharer}
    ${p}=    Admin    plan    --json    config=${fs}
    Plan Should Have No Changes    ${p}
    ${status}=    Evaluate    " ".join(str(i.get("status", "")) for i in $p["items"])
    Should Contain    ${status}    owned (handed over from ${owner})
    Should Not Contain    ${status}    shared with ${sharer}
    Admin    uninstall    --yes    --delete-data    config=${fs}
    Cost Export Should Not Exist    ${owner}
    Bucket Should Not Exist    ${owner}
    Lambda Should Not Exist    ${sharer}
    [Teardown]    Run Keywords    Admin    uninstall    --yes    --delete-data    config=${fs}    rc=any
    ...    AND    Admin    uninstall    --yes    --delete-data    config=${fo}    rc=any

A Setup In Another Region Can Share The Cost Export
    [Documentation]    A setup in OTHER_REGION reads the cost export and bucket of a setup in REGION: its
    ...    plan is clean, its Lambda gets SNAPSHOT_REGION (the bucket's region), and its monthly run
    ...    writes the snapshot into the owner's bucket across regions.
    Skip If    not $OTHER_REGION    set OTHER_REGION in the variable file to run it
    ${xowner}=    Set Variable    ${ID}p
    ${xsharer}=    Set Variable    ${ID}q
    ${fo}=    Write Config With Id    ${xowner}
    ${fs}=    Write Config With Id    ${xsharer}    shared_with=${xowner}    region=${OTHER_REGION}
    Admin    apply    --yes    config=${fo}
    Admin    apply    --yes    config=${fs}
    Lambda Should Exist In    ${xsharer}    ${OTHER_REGION}
    Cost Export Should Not Exist    ${xsharer}
    Bucket Should Not Exist    ${xsharer}
    ${snapshot_region}=    Lambda Setting In    SNAPSHOT_REGION    ${xsharer}    ${OTHER_REGION}
    Should Be Equal    ${snapshot_region}    ${REGION}
    ${p}=    Admin    plan    --json    config=${fs}
    Plan Should Have No Changes    ${p}
    ${status}=    Evaluate    " ".join(str(i.get("status", "")) for i in $p["items"])
    Should Contain    ${status}    shared with ${xowner}
    ${monthly}=    Invoke Monthly Lambda In    ${xsharer}    ${OTHER_REGION}
    ${monthly_errors}=    Evaluate    $monthly.get("errors") or []
    Should Be Empty    ${monthly_errors}
    Snapshot Should Exist In Bucket Of    ${xowner}    ${xsharer}
    Admin    uninstall    --yes    --delete-data    config=${fs}
    Admin    uninstall    --yes    --delete-data    config=${fo}
    Bucket Should Not Exist    ${xowner}
    [Teardown]    Run Keywords    Admin    uninstall    --yes    --delete-data    config=${fs}    rc=any
    ...    AND    Admin    uninstall    --yes    --delete-data    config=${fo}    rc=any

Data Retention Is Kept At None
    [Documentation]    In DATA_RETENTION_REGION, a mode someone chose is a conflict that apply never
    ...    replaces; once it is set to none by hand, apply goes through and plan is clean. The old mode is put back.
    Skip If    not $DATA_RETENTION_REGION    set DATA_RETENTION_REGION in the variable file to run it
    ${old_mode}=    Data Retention Mode    ${DATA_RETENTION_REGION}
    Set Data Retention Mode    ${DATA_RETENTION_REGION}    default
    Set Config    data_retention    {"regions": ["${DATA_RETENTION_REGION}"]}
    ${p}=    Plan
    ${item}=    Plan Op Should Be    ${p}    data retention    conflict
    Should Contain    ${item}[status]    ${DATA_RETENTION_REGION} (default)
    Apply    rc=any
    ${now}=    Data Retention Mode    ${DATA_RETENTION_REGION}
    Should Be Equal    ${now}    default
    Set Data Retention Mode    ${DATA_RETENTION_REGION}    none
    Apply
    ${p}=    Plan
    Plan Should Have No Changes    ${p}
    [Teardown]    Run Keyword If    $DATA_RETENTION_REGION    Run Keywords
    ...    Set Data Retention Mode    ${DATA_RETENTION_REGION}    ${old_mode}
    ...    AND    Set Config    data_retention    {"mode": "unmanaged"}

Uninstall Keeps The Bucket
    Admin    uninstall    --yes
    Lambda Should Not Exist
    Deny Policy Should Not Exist
    Pause Topic Should Not Exist
    Cost Export Should Not Exist
    Bucket Should Exist
    ${exists}=    Daily Schedule Exists
    Should Not Be True    ${exists}
    ${report}=    Central Report
    Should Be Equal    ${report}[status]    uninstalled
    Should Be Equal    ${report}[source]    uninstall

Uninstall With Delete Data Removes The Bucket
    Admin    uninstall    --yes    --delete-data
    Bucket Should Not Exist


*** Keywords ***
Start Account Run
    Start Run
    Set Up Account

Tear Down If Set Up
    Stop Fleet Web
    ${exists}=    Bucket Exists
    IF    ${exists}    Tear Down Run
    ${keep}=    Keep Setup
    IF    not ${keep}    Delete Report Events Queues
    IF    not ${keep}    Delete Report Bucket
    IF    not ${keep}    Delete Fleet Roles

Fleet Web Should List
    [Arguments]    ${setup}
    ${csv}=    Fleet Web Page    /setups?format=csv
    Should Contain    ${csv}    ${setup}

Fleet Web Should Not List
    [Arguments]    ${setup}
    ${csv}=    Fleet Web Page    /setups?format=csv
    Should Not Contain    ${csv}    ${setup}

Report Lists Its Users
    [Arguments]    ${report}
    ${listed}=    Evaluate    len($report.get("people", []))
    Should Be Equal As Integers    ${listed}    ${report}[users][onboarded]

Doctor Upload Check Should Show Last Upload
    ${d}=    Admin    doctor    --json    rc=any
    ${chk}=    Evaluate    next(c for c in $d["checks"] if c["name"] == "central report upload")
    Should Be True    $chk["ok"] and not $chk.get("warn")    ${chk}
    Should Contain    ${chk}[detail]    last upload

Setup Admin Web Login Should Scope To Setup
    [Arguments]    ${base}    ${setup}    ${other}
    ${login_out}=    Admin    web    login    --no-browser    ${base}
    ${scoped_csv}=    Fleet Web Redeem And Get    ${login_out}    /setups?format=csv
    Should Contain    ${scoped_csv}    ${setup}
    Should Not Contain    ${scoped_csv}    ${other}

Daily Report Should Include Config Snapshot And Overrides
    [Arguments]    ${ov_email}
    Invoke Daily Lambda
    ${report}=    Central Report
    Should Be Equal    ${report}[source]    lambda
    ${baselines}=    Evaluate    $report.get("baseline_models") or []
    Should Be True    len($baselines) >= 10    expected baseline_models in daily report: ${report}
    ${cfg}=    Evaluate    $report.get("config") or {}
    Dictionary Should Contain Key    ${cfg}    applied_at
    Should Not Be Empty    ${cfg}[applied_at]    missing config.applied_at: ${report}
    Dictionary Should Contain Key    ${cfg}    yaml
    Should Contain    ${cfg}[yaml]    ${ID}
    Should Contain    ${cfg}[yaml]    limit_usd: 5
    ${by_email}=    Evaluate    {u.get("email"): u for u in ($report.get("people") or [])}
    Dictionary Should Contain Key    ${by_email}    ${ov_email}
    ${ov}=    Set Variable    ${by_email}[${ov_email}]
    Should Be Equal As Numbers    ${ov}[limit_usd]    5
    Should Be Equal As Integers    ${ov}[pause_at_percent]    90
    Should Be Equal    ${ov}[alert_at_percent]    ${{[50, 75]}}
