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


