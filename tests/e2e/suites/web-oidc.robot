*** Settings ***
Documentation       The web app's real sign-in, with no AWS: bedrock-fleet-web serve signs in with a local
...                 identity provider (Keycloak, which run.sh web starts from
...                 resources/keycloak/fleet-realm.json) by authorization code with PKCE. Headless
...                 Chromium fills the IdP's login page; the IdP admin API changes users' groups.
...                 Three app instances: one asks for offline_access and gets a refresh token, another
...                 uses a client that gets none, so its group checks sign in at the IdP again, and a
...                 third, on that client too, also signs out at the IdP (BEDROCK_FLEET_OIDC_IDP_LOGOUT).
...
...                 Realm users, all with the password e2e-password and in the unmapped group staff:
...                 alice (fleet-admins), bob and erin (fleet-admins, fleet-platform),
...                 carol (fleet-platform), frank (fleet-apac-admins, an account admin) and dave (no admin group).
Library             ../lib/FleetWeb.py
Library             String
Suite Setup         Start The Fleet With The IdP
Suite Teardown      Stop Everything
Test Teardown       No Browser Errors Except Status Pages
Test Tags           web    oidc


*** Variables ***
${GLOBAL_ROLE}      Global admin
${GROUP_ROLE}       Group admin: platform-team
# The shortest group check the app allows.
${REFRESH}          1m


*** Test Cases ***
Sign-In Goes Through The Identity Provider
    [Documentation]    A signed-out page sends the browser to the IdP's login page (code flow with PKCE),
    ...    and after the password back to the page it asked for.
    ${login}    ${status}=    Sign In With The IdP    alice    idp    /users?month=2026-01
    Should Contain    ${login}    /protocol/openid-connect/auth?
    Should Contain    ${login}    client_id=bedrock-fleet&
    Should Contain    ${login}    code_challenge_method=S256
    Should Contain    ${login}    offline_access
    Should Be Equal As Integers    ${status}    200
    ${path}=    Current Path
    Should Be Equal    ${path}    /users?month=2026-01
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    ${GLOBAL_ROLE}
    ${who}=    Get Text    .acct .user
    Should Contain    ${who}    alice@example.com
    @{cookies}=    Cookie Names
    Should Not Contain    ${cookies}    bedrock-fleet-login    the sign-in state is gone once used

The Groups Claim Decides What Each Admin Sees
    ${login}    ${status}=    Sign In With The IdP    carol    idp
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    ${GROUP_ROLE}
    ${status}=    Go To    /access
    Should Be Equal As Integers    ${status}    403
    ${login}    ${status}=    Sign In With The IdP    frank    idp
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    Account admin: apac (777788889999)
    ${status}=    Go To    /groups
    Should Be Equal As Integers    ${status}    403
    ${login}    ${status}=    Sign In With The IdP    dave    idp
    Should Be Equal As Integers    ${status}    403
    ${msg}=    Get Text    .card p
    Should Contain    ${msg}    signed in as dave@example.com, but none of your groups may use this app
    @{cookies}=    Cookie Names
    Should Not Contain    ${cookies}    bedrock-fleet
    Audit Should Show    dave@example.com    denied
    Audit Should Show    carol@example.com    sign-in

Group Changes Take Effect At The Next Group Check
    [Documentation]    The IdP drops users from groups while they're signed in. At the next group check
    ...    (${REFRESH} here), the app with a refresh token asks the IdP without the browser
    ...    leaving the app; the app without one sends the browser to sign in at the IdP again,
    ...    which it does without a password while the IdP's session lasts.
    [Tags]    slow
    Sign In With The IdP    bob    idp
    ${offline}=    IdP Offline Sessions    bob    bedrock-fleet
    Should Be True    ${offline} >= 1    offline_access gave the app an offline refresh token
    Sign In With The IdP    carol    idp
    Sign In With The IdP    erin    idp-no-refresh
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    ${GLOBAL_ROLE}
    Remove From IdP Group    bob    fleet-admins
    Remove From IdP Group    carol    fleet-platform
    Remove From IdP Group    erin    fleet-admins
    Sleep    ${REFRESH} 5s    until the sessions' group checks are due

    Switch To Session    bob
    Forget Navigations
    Reload Page
    Should Not Have Visited The IdP
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    ${GROUP_ROLE}    bob is a group admin now
    ${status}=    Go To    /access
    Should Be Equal As Integers    ${status}    403

    Switch To Session    carol
    Forget Navigations
    ${status}=    Go To    /
    Should Not Have Visited The IdP
    Should Be Equal As Integers    ${status}    403
    ${msg}=    Get Text    .card p
    Should Contain    ${msg}    no longer give you access
    @{cookies}=    Cookie Names
    Should Not Contain    ${cookies}    bedrock-fleet    the session is gone

    Switch To Session    erin
    Forget Navigations
    Reload Page
    ${visited}=    Visited The IdP
    Should Be True    ${visited}    without a refresh token, the app signs in at the IdP again
    ${path}=    Current Path
    Should Be Equal    ${path}    /
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    ${GROUP_ROLE}

    Audit Should Show    bob@example.com    access-changed
    Audit Should Show    carol@example.com    denied

Sign Out Ends The App's Session
    [Documentation]    Sign out drops the app's session. The IdP's own session stays (signing out at
    ...    the IdP is off by default), so signing in again needs no password while it lasts. (On the app
    ...    without offline_access: Keycloak ends the browser's session once it gives an offline token.)
    Sign In With The IdP    alice    idp-no-refresh
    Click    .acct summary
    Click And Wait For Navigation    form[action="/logout"] button
    ${path}=    Current Path
    Should Be Equal    ${path}    /signed-out
    @{cookies}=    Cookie Names
    Should Not Contain    ${cookies}    bedrock-fleet
    ${status}=    Go To    /users
    Should Be Equal As Integers    ${status}    200
    ${path}=    Current Path
    Should Be Equal    ${path}    /users
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    ${GLOBAL_ROLE}
    Audit Should Show    alice@example.com    sign-out    app=idp-no-refresh

Sign Out Can End The IdP Session Too
    [Documentation]    With BEDROCK_FLEET_OIDC_IDP_LOGOUT, Sign out sends the browser to the IdP's
    ...    end_session_endpoint with the session's ID token as the hint. The IdP ends its session
    ...    without asking and sends the browser back to /signed-out, so the next sign-in needs the
    ...    password. The page allows the IdP in its CSP form-action, or the browser would block it.
    Sign In With The IdP    alice    idp-logout
    Forget Navigations
    Sign Out
    ${visited}=    Visited The IdP
    Should Be True    ${visited}    Sign out went by the IdP
    ${path}=    Current Path
    Should Be Equal    ${path}    /signed-out
    ${msg}=    Get Text    .card p
    Should Contain    ${msg}    signed out of the app and of your identity provider
    @{cookies}=    Cookie Names
    Should Not Contain    ${cookies}    bedrock-fleet
    ${asked}=    The IdP Asks For A Password    /users
    Should Be True    ${asked}    the IdP's session should be over
    Audit Should Show    alice@example.com    sign-out    app=idp-logout


*** Keywords ***
Start The Fleet With The IdP
    Wait For The IdP
    ${n}=    Start Fake Fleet
    Log    seeded ${n} objects
    Start Web App With The IdP    idp    bedrock-fleet    scopes=openid,email,profile,offline_access
    ...    group_refresh=${REFRESH}
    Start Web App With The IdP    idp-no-refresh    bedrock-fleet-no-refresh    group_refresh=${REFRESH}
    Start Web App With The IdP    idp-logout    bedrock-fleet-no-refresh    idp_logout=${True}

Should Not Have Visited The IdP
    ${visited}=    Visited The IdP
    Should Not Be True    ${visited}    the browser went to the IdP

Audit Should Show
    [Documentation]    Alice, a global admin, finds the event for the email on the Sign-ins page.
    [Arguments]    ${email}    ${event}    ${app}=idp
    ${current}=    Current Session
    Sign In With The IdP    auditor    ${app}    /audit    user=alice
    @{people}=    Option Values    select[name="person"]
    Should Contain    ${people}    ${email}    the Person filter lists everyone in the log
    Go To    /audit?event=${event}&person=${email}
    @{rows}=    Get Texts    table#audit-t tbody tr
    ${found}=    Set Variable    ${False}
    FOR    ${row}    IN    @{rows}
        IF    $email in $row and $event in $row.split()
            ${found}=    Set Variable    ${True}
        END
    END
    Should Be True    ${found}    no ${event} event for ${email} in:\n${{ "\\n".join($rows) }}
    Switch To Session    ${current}

No Browser Errors Except Status Pages
    [Documentation]    The 403 pages log the failed load as a console error; nothing else may.
    ${errors}=    Pop Browser Errors
    FOR    ${e}    IN    @{errors}
        Should Match Regexp    ${e}    status of 403
    END
