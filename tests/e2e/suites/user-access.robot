*** Settings ***
Documentation       What a user does: bedrock setup, calls through the personal role, bedrock doctor, usage and models, the
...                 block on direct SSO calls (bedrock-admin block), and a manual pause seen from the user's side.
...                 Needs SSO_PROFILE signed in (bedrock login) in the same account. The runner is added as
...                 a user of the run's own setup (id e2e<hex>); the user CLI writes to a copy of ~/.aws/config,
...                 never the real one.
Resource            ../resources/common.resource
Suite Setup         Start User Access Run
Suite Teardown      Tear Down Run
Test Tags           user-access


*** Variables ***
${PROFILE}      bedrock


*** Test Cases ***
Setup Writes A Working Profile
    [Documentation]    bedrock setup --id finds the personal role from the SSO email, as the setup
    ...    command apply prints for a setup that isn't the default id.
    Should Be Equal    ${SETUP_COMMAND}    bedrock setup --id ${ID}
    ${r}=    Bedrock    setup    --source-profile    ${SSO_PROFILE}    --id    ${ID}    --region    ${REGION}
    ...    --profile-name    ${PROFILE}    output=result    rc=any
    Should Be Equal As Integers    ${r.rc}    0    setup or its doctor failed:\n${r.stdout}\n${r.stderr}
    ${text}=    User Aws Config Text
    Should Contain    ${text}    [profile ${PROFILE}]
    Should Contain    ${text}    role_session_name = ${SSO_EMAIL}
    Should Contain    ${text}    source_profile = ${SSO_PROFILE}
    Should Contain    ${text}    role_arn = ${ROLE_ARN}

Setup With A Wrong Id Changes Nothing
    [Documentation]    STS denies a role that doesn't exist, so setup stops before writing.
    ${before}=    User Aws Config Text
    ${r}=    Bedrock    setup    --source-profile    ${SSO_PROFILE}    --id    ${ID}x    --region    ${REGION}
    ...    --profile-name    ${PROFILE}    --yes    output=result    rc=any
    Should Not Be Equal As Integers    ${r.rc}    0
    Should Contain    ${r.stderr}    so the profile is unchanged
    ${after}=    User Aws Config Text
    Should Be Equal    ${after}    ${before}

Setup Again Reuses The Profile's Id
    ${r}=    Bedrock    setup    --source-profile    ${SSO_PROFILE}    --region    ${REGION}
    ...    --profile-name    ${PROFILE}    --yes    output=result    rc=any
    Should Be Equal As Integers    ${r.rc}    0    setup or its doctor failed:\n${r.stdout}\n${r.stderr}
    ${text}=    User Aws Config Text
    Should Contain    ${text}    role_arn = ${ROLE_ARN}

The Personal Role Works
    ${arn}=    Identity    ${PROFILE}
    ${role}=    Role Of    me
    Should Contain    ${arn}    assumed-role/${role}/${SSO_EMAIL}
    FOR    ${m}    IN    @{MODELS}
        Model Call Should Work    ${PROFILE}    ${m}
    END

Baseline Models Need Not Be Listed
    [Documentation]    A set models: always allows the built-in baseline models (models.toml) too.
    ${m}=    Baseline Only Model
    Skip If    not $m    MODELS lists every baseline model
    Model Call Should Work    ${PROFILE}    ${m}

Other Providers' Models Work
    [Documentation]    The baseline's other providers' models work through their us. profiles. IAM allows
    ...    them like Claude models (any prefix, any region); unlisted versions and other providers'
    ...    models are denied by IAM.
    ${us}=    Us Models
    Skip If    not $us    REGION is not a US region
    FOR    ${model}    IN    @{us}
        Model Call Should Work    ${PROFILE}    ${model}
    END
    Model Call Should Be Denied    ${PROFILE}    us.amazon.nova-micro-v1:0    explicit=False

Responses API Calls Work With An OpenAI Model
    [Documentation]    Codex calls the Responses API, which authorizes the model and the account's default
    ...    project (InvokeDefaultProject in bedrock-invoke).
    ${m}=    Openai Model
    Skip If    not $m    REGION is not a US region
    ${r}=    Responses Call    ${PROFILE}    ${m}
    Should Be True    $r["ok"]    Responses call failed: ${r}

Only Listed Models Can Be Called
    [Documentation]    models: is an allow-list: a Claude model neither the file nor the baseline lists is
    ...    denied by IAM (no Allow, so not an explicit deny). A denied call costs nothing.
    ${m}=    Unlisted Model
    Skip If    not $m    MODELS or the baseline lists every model this test could use
    Model Call Should Be Denied    ${PROFILE}    ${m}    explicit=False

Doctor Passes
    ${d}=    Bedrock    doctor    --profile-name    ${PROFILE}    --json
    Should Be True    $d["ok"]

An Expired SSO Token Is Renewed
    [Documentation]    The token cache bedrock login writes (or aws sso login) holds the refresh token the SDK
    ...    renews an expired sign-in with. Runs on a copy of the cache in a temporary HOME; skipped when
    ...    SSO_PROFILE has no sso_session or the cache has no refresh token.
    ${d}=    Doctor Refreshes Expired SSO Token    ${PROFILE}
    Should Be True    $d["ok"]

Usage Reads The User's Own Budget
    [Documentation]    The personal role may read its own budget and tags.
    ${u}=    Bedrock    usage    --profile-name    ${PROFILE}    --json
    Should Be Equal    ${u["state"]}    active
    Should Be True    $u["limit_usd"] > 0

Usage Without A Daily Usage File Says So
    [Documentation]    S3 answers a missing file with AccessDenied to a role that may not list it: bedrock
    ...    must show that as no daily usage yet, not as a permission problem.
    ${u}=    Bedrock    usage    --profile-name    ${PROFILE}    --month    2020-01    --json
    Should Start With    ${u}[note]    No daily usage yet

Usage Reads The User's Own Daily Usage File
    [Documentation]    The role finds its file through its bedrock-admin:usage tag and reads it.
    Invoke Daily Lambda
    ${u}=    Bedrock    usage    --profile-name    ${PROFILE}    --days    3    --json
    Dictionary Should Not Contain Key    ${u}    note
    Length Should Be    ${u}[days]    3

Models Lists The Role's Allowed Models
    [Documentation]    bedrock models reads the personal role's own policy: the run's models: and the
    ...    region's baseline models, without other geographies' profiles.
    ${m}=    Bedrock    models    --profile-name    ${PROFILE}    --json
    Should Be Equal    ${m["source"]}    role
    Should Not Be True    $m["any_claude"]
    ${allowed}=    Allowed Models
    Lists Should Be Equal    ${m["models"]}    ${allowed}    ignore_order=True

Direct SSO Calls Are Denied
    [Documentation]    bedrock-admin block. Skipped with a note when the org admin hasn't applied the deny to the
    ...    runner's permission set in the test account.
    ${denied}=    Model Call Is Denied    sso
    Skip If    not ${denied}    bedrock-admin block isn't applied to permission set ${SSO_PERMISSION_SET}: direct SSO calls work
    Model Call Should Be Denied    sso    explicit=True

A Manual Pause Denies Calls And Unpause Restores Them
    Admin    pause    ${SSO_EMAIL}    --reason    e2e user-access
    Wait Until Keyword Succeeds    3 min    10 s    Model Call Should Be Denied    ${PROFILE}    explicit=True
    ${m}=    Openai Model
    IF    $m
        ${r}=    Responses Call    ${PROFILE}    ${m}
        Should Contain    ${r}[body]    explicit deny    the pause must stop Responses calls too: ${r}
    END
    ${d}=    Bedrock    doctor    --profile-name    ${PROFILE}    --json    rc=2
    ${fixes}=    Evaluate    " ".join(c.get("fix", "") for c in $d["checks"] if not c["ok"])
    Should Contain    ${fixes}    paused    ignore_case=True
    ${u}=    Bedrock    usage    --profile-name    ${PROFILE}    --json
    Should Be Equal    ${u["state"]}    paused
    Should Contain    ${u["detail"]}    e2e user-access
    Admin    unpause    ${SSO_EMAIL}
    Wait Until Keyword Succeeds    3 min    10 s    Model Call Should Work    ${PROFILE}
    [Teardown]    Admin    unpause    ${SSO_EMAIL}    rc=any


*** Keywords ***
Start User Access Run
    Start AWS Run
    Start SSO
    Add User    me
    ${r}=    Apply
    ${cmds}=    Evaluate    [c["command"] for c in $r.json["setup_commands"] if c["email"] == $SSO_EMAIL]
    Set Suite Variable    ${SETUP_COMMAND}    ${cmds}[0]
    ${arn}=    Role Arn Of    me
    Set Suite Variable    ${ROLE_ARN}    ${arn}
    Wait Until Sso Can Assume    ${ROLE_ARN}
    ${ps}=    Get Sso Permission Set
    Set Suite Variable    ${SSO_PERMISSION_SET}    ${ps}
