*** Settings ***
Documentation       Personal roles, budgets and SNS pause notifications: onboarding, changes in place, offboarding,
...                 manual pause and unpause, users, and the monthly Lambda. The run's own setup (id e2e<hex>).
Resource            ../resources/common.resource
Suite Setup         Start AWS Run
Suite Teardown      Tear Down Run
Test Tags           users


*** Test Cases ***
Add A User
    Add User    a
    ${r}=    Apply
    User Should Be Set Up    a    1    100    80
    ${email}=    User Email    a
    ${cmd}=    Evaluate    [c["command"] for c in $r.json["setup_commands"] if c["email"] == $email]
    Should Start With    ${cmd}[0]    bedrock setup
    Plan Should Show No Changes

Defaults And Overrides
    Set Config    defaults.pause_at_percent    90
    Set Config    defaults.alert_at_percent    [50, 75]
    Add User    b    limit_usd=3    pause_at_percent=120    alert_at_percent=[60]
    Add User    c
    Apply
    User Should Be Set Up    a    1    90    50    75
    User Should Be Set Up    b    3    120    60
    User Should Be Set Up    c    1    90    50    75
    Plan Should Show No Changes

No Alerts
    Set User    c    alert_at_percent    []
    Apply
    User Should Be Set Up    c    1    90

A User's Own Product Retags Only That Role
    Set User    c    product    e2e-other
    ${i}=    User Plan Op Should Be    c    update
    Should Contain    ${i}[details]    tag product "${PRODUCT}" → "e2e-other"
    Apply
    ${c}=    Role Of    c
    ${a}=    Role Of    a
    Role Tag Should Be    ${c}    product    e2e-other
    Role Tag Should Be    ${a}    product    ${PRODUCT}
    Plan Should Show No Changes
    Unset User    c    product
    Apply
    Role Tag Should Be    ${c}    product    ${PRODUCT}

Changes Update Limit And Pause Threshold In Place
    Set User    b    limit_usd    5
    Set User    b    pause_at_percent    150
    Set User    b    alert_at_percent    [70, 90]
    ${i}=    User Plan Op Should Be    b    update
    ${details}=    Evaluate    ", ".join($i["details"])
    Should Contain    ${details}    limit 3 → 5
    Should Contain    ${details}    pause_at 120% → 150%
    Should Not Be True    ${i.get("needs_yes", False)}
    Apply
    User Should Be Set Up    b    5    150    70    90

Drift In A Budget Is Fixed
    ${budget}=    Budget Of    a
    Set Budget Limit Directly    ${budget}    7
    ${i}=    User Plan Op Should Be    a    update
    Should Contain    ${i}[details]    limit 7 → 1
    Apply
    Budget Limit Should Be    ${budget}    1

Removing A User Needs Yes
    Remove User    c
    ${i}=    User Plan Op Should Be    c    delete
    Should Be Equal    ${i}[needs_yes]    ${True}
    Admin    apply    rc=1
    ${role}=    Role Of    c
    Role Should Exist    ${role}
    Admin    apply    --no-delete
    Role Should Exist    ${role}
    ${p}=    Plan    --no-delete
    ${email}=    User Email    c
    ${i}=    Plan Item    ${p}    ${email}
    Should Be Equal    ${i}[status]    offboard skipped (--no-delete)
    Apply
    User Should Be Gone    c

Pause By Hand
    ${role}=    Role Of    a
    ${email}=    User Email    a
    ${r}=    Admin    pause    ${email}    --reason    e2e test    --json
    Should Be Equal    ${r}[result]    paused
    Deny Policy Should Be Attached    ${role}
    Role Tag Should Be    ${role}    bedrock:pause-reason    e2e test
    Pause State Should Be    a    paused-by-hand

Users Shows Pause State And That Nobody Has Set Up
    [Documentation]    Nobody in this suite uses a personal role, so every role shows "never".
    ${u}=    Admin    users    --json
    ${a}=    User Email    a
    ${b}=    User Email    b
    ${rows}=    Evaluate    {r["email"]: r for r in $u["users"]}
    Should Be Equal    ${rows}[${a}][pause]    paused-by-hand
    Should Be Equal    ${rows}[${b}][pause]    armed
    Should Be Equal    ${rows}[${a}][set_up]    never
    Should Be Equal As Integers    ${u}[totals][onboarded]    ${{len($u["users"])}}
    Should Be Equal As Integers    ${u}[totals][set_up]    0
    Should Be Equal As Integers    ${u}[totals][paused]    1

Apply Leaves A Manual Pause
    Apply
    ${role}=    Role Of    a
    Deny Policy Should Be Attached    ${role}
    Pause State Should Be    a    paused-by-hand

The Monthly Lambda Leaves A Manual Pause And Saves A Snapshot
    ${result}=    Invoke Monthly Lambda
    Pause State Should Be    a    paused-by-hand
    ${role}=    Role Of    a
    Deny Policy Should Be Attached    ${role}
    Pause State Should Be    b    armed
    Lambda Snapshot Should Exist    ${result}
    ${email}=    User Email    a
    ${u}=    Evaluate    [i for i in $result["snapshot"]["users"] if i["email"] == $email][0]
    Should Be Equal    ${u}[state]    paused-by-hand
    Should Be Equal As Numbers    ${u}[limit_usd]    1
    Should Be Equal    ${u}[product]    ${PRODUCT}

Unpause
    ${role}=    Role Of    a
    ${email}=    User Email    a
    ${r}=    Admin    unpause    ${email}    --reason    done    --json
    Should Be Equal    ${r}[result]    removed-manual-pause
    Deny Policy Should Not Be Attached    ${role}
    Role Should Not Have Tag    ${role}    bedrock:paused-by
    Role Tag Should Be    ${role}    bedrock:unpause-reason    done
    Pause State Should Be    a    armed

Unpause An Armed User Changes Nothing
    ${email}=    User Email    b
    ${r}=    Admin    unpause    ${email}    --json
    Should Be Equal    ${r}[result]    not-paused
    Pause State Should Be    b    armed

Upgrade From Legacy Budget Actions Migrates In Place
    [Documentation]    Simulates an existing setup on legacy AWS Budget Actions and verifies that
    ...    bedrock-admin apply (without --yes) migrates the user to SNS pause notifications, deletes
    ...    the legacy Budget Action and legacy bedrock-budget-actions-<id> role, and leaves no drift.
    ${legacy_role}=    Legacy Budget Actions Role Name
    Create Legacy Budget Actions Role
    Convert User To Legacy Budget Action    b    150
    ${p}=    Plan
    ${u}=    User Plan Op Should Be    b    update
    Should Not Be True    ${u.get("needs_yes", False)}
    ${r}=    Plan Item    ${p}    legacy budget actions role ${legacy_role}    account
    Should Be Equal    ${r}[op]    delete
    Should Not Be True    ${r.get("needs_yes", False)}
    Admin    apply
    Pause Topic Should Exist
    Pause Topic Subscription Should Exist
    ${budget}=    Budget Of    b
    Budget Pause Threshold Should Be    ${budget}    150
    Budget Actions Should Be Empty    ${budget}
    Role Should Not Exist    ${legacy_role}
    Pause State Should Be    b    armed
    Plan Should Show No Changes
    ${d}=    Admin    doctor    --json    rc=any
    ${bad}=    Evaluate    [c["name"] for c in $d["checks"] if not c["ok"] and c["name"] != "cost export data"]
    Should Be Empty    ${bad}    doctor failed: ${d}

Offboard Everyone
    Set Users
    Apply
    User Should Be Gone    a
    User Should Be Gone    b
