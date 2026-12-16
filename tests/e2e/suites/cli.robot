*** Settings ***
Documentation       Smoke test of the two built Linux binaries, with no AWS config or credentials at all.
...                 Config validation, flags and output formats are covered by the Go unit tests; this
...                 suite checks only that the shipped binaries run and that the main flow works end to end
...                 up to the first AWS call.
Resource            ../resources/common.resource
Suite Setup         Start Run    needs_aws=False
Test Tags           cli


*** Test Cases ***
Both Binaries Run
    ${out}=    Admin    --version    config=none
    Should Start With    ${out}    bedrock-admin version
    ${out}=    Bedrock    --version
    Should Start With    ${out}    bedrock version
    ${out}=    Admin    --help    config=none
    Should Contain    ${out}    bedrock-admin plan
    ${out}=    Bedrock    --help
    Should Contain    ${out}    bedrock setup

Configure Then Plan Stops At The AWS Call
    [Documentation]    configure writes a file that loads; plan then fails on the missing credentials (exit 1).
    ${f}=    Set Variable    ${OUTPUT DIR}/work/configured.yaml
    Admin    configure    --yes    --id    p    --account    111122223333    --region    eu-central-1    --product    p
    ...    --id    e2ecli    config=${f}
    File Should Exist    ${f}
    ${r}=    Admin    plan    config=${f}    rc=1    output=result
    Should Not Contain    ${r.stderr}    invalid config
    Should Contain    ${r.stderr}    AWS credentials
    ${d}=    Admin    doctor    --json    config=${f}    rc=2
    Should Be True    $d["checks"][0]["ok"]
    Should Be Equal    ${d}[checks][1][name]    credentials

Setup ID Separators Are Accepted By Admin And Fleet CLIs
    [Documentation]    Setup IDs with - or _ separators are accepted by bedrock-admin configure/plan
    ...    and by bedrock-fleet --id and --member flags up to the first AWS call.
    ${f}=    Set Variable    ${OUTPUT DIR}/work/sep-id.yaml
    Admin    configure    --yes    --id    suse-ai    --account    111122223333    --region    eu-central-1
    ...    --product    p    config=${f}
    File Should Exist    ${f}
    ${content}=    Get File    ${f}
    Should Contain    ${content}    id: suse-ai
    ${r}=    Admin    plan    config=${f}    rc=1    output=result
    Should Not Contain    ${r.stderr}    invalid config
    Should Contain    ${r.stderr}    AWS credentials
    ${r}=    Fleet    report    --id    suse-ai    config=none    rc=1    output=result
    Should Not Contain    ${r.stderr}    invalid
    ${r}=    Fleet    group    add    team    --member    111122223333/suse-ai
    ...    --reader    arn:aws:iam::111122223333:role/r    config=none    rc=1    output=result
    Should Not Contain    ${r.stderr}    invalid member
    Should Not Contain    ${r.stderr}    invalid id

Non-TTY Profile Selection Lists Configured Profiles
    [Documentation]    Without --profile, AWS_PROFILE, [default] or ambient credentials, non-TTY
    ...    runs fail cleanly and list the configured profiles instead of prompting.
    ${aws_cfg}=    Write Multi Profile AWS Config
    ${cfg_file}=    Set Variable    ${OUTPUT DIR}/work/profile-nontty.yaml
    Admin    configure    --yes    --id    e2eprof    --account    111122223333    --region    eu-central-1
    ...    --product    p    config=${cfg_file}
    ${res}=    Admin    plan    config=${cfg_file}    aws_config=${aws_cfg}    rc=1    output=result
    Should Contain    ${res.stderr}    dev-admin
    Should Contain    ${res.stderr}    prod-admin
    Should Not Contain    ${res.stderr}    Select AWS profile
    ${res}=    Fleet    report    --id    e2eprof    config=none    aws_config=${aws_cfg}    rc=1    output=result
    Should Contain    ${res.stderr}    dev-admin
    Should Contain    ${res.stderr}    prod-admin
    Should Not Contain    ${res.stderr}    Select AWS profile
    ${res}=    Bedrock    login    aws_config=${aws_cfg}    rc=1    output=result
    Should Contain    ${res.stderr}    dev-admin
    Should Contain    ${res.stderr}    prod-admin
    Should Not Contain    ${res.stderr}    Select SSO session

Interactive PTY Profile Selection Prompts On Stderr And Uses Chosen Profile
    [Documentation]    On a terminal, the numbered picker renders on stderr, accepts a number or
    ...    profile name, and proceeds to the AWS call without re-prompting.
    ${aws_cfg}=    Write Multi Profile AWS Config
    ${cfg_file}=    Set Variable    ${OUTPUT DIR}/work/profile-pty.yaml
    Admin    configure    --yes    --id    e2epty    --account    111122223333    --region    eu-central-1
    ...    --product    p    config=${cfg_file}
    ${res}=    Admin    plan    config=${cfg_file}    aws_config=${aws_cfg}    pty_input=2\n    rc=1    output=result
    Should Not Contain    ${res.stdout}    Configured AWS profiles
    Should Contain    ${res.stderr}    Configured AWS profiles:
    Should Contain    ${res.stderr}    1) dev-admin
    Should Contain    ${res.stderr}    2) prod-admin
    Should Contain    ${res.stderr}    Select AWS profile
    ${prompt_count}=    Get Count    ${res.stderr}    Select AWS profile
    Should Be Equal As Integers    ${prompt_count}    1
    Should Contain    ${res.stderr}    bedrock-admin login --profile prod-admin
    ${res}=    Fleet    report    --id    e2epty    config=none    aws_config=${aws_cfg}    pty_input=dev-admin\n
    ...    rc=1    output=result
    Should Not Contain    ${res.stdout}    Configured AWS profiles
    Should Contain    ${res.stderr}    Configured AWS profiles:
    Should Contain    ${res.stderr}    1) dev-admin
    Should Contain    ${res.stderr}    2) prod-admin
    Should Contain    ${res.stderr}    Select AWS profile
    ${prompt_count}=    Get Count    ${res.stderr}    Select AWS profile
    Should Be Equal As Integers    ${prompt_count}    1
    Should Contain    ${res.stderr}    bedrock-admin login --profile dev-admin


*** Keywords ***
Write Multi Profile AWS Config
    ${text}=    Catenate    SEPARATOR=\n
    ...    [sso-session corp-dev]
    ...    sso_start_url = https://dev.awsapps.com/start
    ...    sso_region = us-west-2
    ...    ${EMPTY}
    ...    [sso-session corp-prod]
    ...    sso_start_url = https://prod.awsapps.com/start
    ...    sso_region = eu-central-1
    ...    ${EMPTY}
    ...    [profile dev-admin]
    ...    sso_session = corp-dev
    ...    sso_account_id = 111122223333
    ...    sso_role_name = BedrockAdmin
    ...    region = us-west-2
    ...    ${EMPTY}
    ...    [profile prod-admin]
    ...    sso_session = corp-prod
    ...    sso_account_id = 444455556666
    ...    sso_role_name = BedrockAdmin
    ...    region = eu-central-1
    ${path}=    Write Aws Config    ${text}    multi-profile.aws
    RETURN    ${path}



