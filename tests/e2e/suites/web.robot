*** Settings ***
Documentation       The web app in a browser, with no AWS: bedrock-fleet-web serve reads a fake S3 bucket
...                 (moto) seeded with a year of reports, usage and groups, and stores it in SQLite. Most
...                 instances use the dev sign-in, which signs everyone in as one IAM role, so a global
...                 admin and a group admin are two instances. One instance uses the AWS sign-in: a fake
...                 STS answers for a few access keys, and bedrock-fleet web login --no-browser prints
...                 the link the browser opens. Headless Chromium (Playwright) loads the pages; every
...                 test fails on a console error, such as a CSP violation. The numbers themselves are
...                 covered by the Go unit tests.
Library             ../lib/FleetWeb.py
Library             String
Library             Collections
Suite Setup         Start The Fleet
Suite Teardown      Stop Everything
Test Teardown       No Browser Errors
Test Tags           web


*** Test Cases ***
Signed Out Requests Go To The Sign-In
    [Documentation]    Pages redirect to the sign-in and keep where they were going; the health checks are open.
    ${status}    ${location}=    Get Without Session    /users?month=2026-01
    Should Be Equal As Integers    ${status}    302
    Should Be Equal    ${location}    /login?next=%2Fusers%3Fmonth%3D2026-01
    ${status}    ${location}=    Get Without Session    /readyz
    Should Be Equal As Integers    ${status}    200
    ${status}    ${location}=    Get Without Session    /api/dashboard
    Should Be Equal As Integers    ${status}    401

The Dashboard Shows Cards And Charts
    Sign In As    global
    ${path}=    Current Path
    Should Be Equal    ${path}    /
    ${h1}=    Get Text    h1
    Should Be Equal    ${h1}    Usage overview
    ${scope}=    Get Text    .acct .role
    Should Be Equal    ${scope}    Global admin
    ${kpis}=    Count Elements    .card.kpi
    Should Be Equal As Integers    ${kpis}    5
    ${spend}=    Get Text    .card.kpi >> nth=0 >> .val
    Should Match Regexp    ${spend}    ^\\$[0-9,]+$
    ${charts}=    Charts Should Render
    Should Be Equal As Integers    ${charts}    3
    IF    ${{ datetime.datetime.now(datetime.timezone.utc).day > 1 }}
        # The forecast needs a complete day of the month.
        ${spend_chart}=    Get Text    [data-chart="spend"] .plot
        Should Match Regexp    ${spend_chart}    forecast \\$[0-9,]+
    END
    ${rows}=    Count Elements    table#setups tbody tr
    Should Be Equal As Integers    ${rows}    4    the four installed setups; the removed two are hidden
    ${setup_card}=    Count Elements    \#card-by-setup .hb a
    Should Be Equal As Integers    ${setup_card}    4    By setup card lists each visible setup as a link
    Page Should Contain    platform
    ${admin}=    Count Elements    aside nav a[href="/access"]
    Should Be Equal As Integers    ${admin}    1
    Take Screenshot    dashboard

Months Compare On The Dashboard
    [Documentation]    Comparing with two earlier months adds a series per month to the spend chart and
    ...    keeps the choice in the URL.
    Sign In As    global
    @{months}=    Option Values    select[name="month"]
    ${prev}=    Set Variable    ${months}[1]
    ${prev2}=    Set Variable    ${months}[2]
    Select And Wait For Navigation    select[name="compare"] >> nth=0    ${prev}
    ${path}=    Current Path
    Should Contain    ${path}    compare=${prev}
    Select And Wait For Navigation    select[name="compare"] >> nth=1    ${prev2}
    ${path}=    Current Path
    Should Contain    ${path}    compare=${prev}
    Should Contain    ${path}    compare=${prev2}
    ${delta}=    Get Text    .card.kpi >> nth=0 >> .delta
    Should Contain    ${delta}    vs
    Charts Should Render
    ${series}=    Count Elements    [data-chart="spend"] .fallback thead th.num:has-text("cumulative")
    Should Be Equal As Integers    ${series}    3    this month and the two compared
    ${regions}=    Get Text    \#card-by-region .hint
    Should Contain    ${regions}    vs

A Month Total Is Its Days, On Every Page And In The CLI
    [Documentation]    A finished month's spend is the same on Spend per month, the sum of its days, the
    ...    dashboard and `bedrock-fleet report --by month`: months take each setup's month total once,
    ...    not a sum of month-to-date snapshots. Days are rounded to the cent, hence the small tolerance.
    Sign In As    global    /spend?by=month&months=6
    @{months}=    Option Values    select[name="month"]
    ${month}=    Set Variable    ${months}[1]
    ${csv}=    Fetch CSV
    ${total}=    CSV Value    ${csv}    ${month}
    Should Be True    ${total} > 0
    Go To    /spend?by=day&month=${month}
    ${csv}=    Fetch CSV
    ${days}=    CSV Sum    ${csv}
    Should Be True    abs(${days} - ${total}) < 0.5    days ${days} vs month ${total}
    ${dash}=    Fetch JSON    /api/dashboard?month=${month}&compare=none
    Should Be Equal As Numbers    ${dash}[summary][spend_usd]    ${total}    precision=2
    ${rc}    ${out}=    Fleet Report    --by    month    --months    6    --format    csv
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${cli}=    CSV Value    ${out}    ${month}
    Should Be Equal As Numbers    ${cli}    ${total}    precision=2

Choosing A Month Keeps The Dashboard Whole
    [Documentation]    Every Month and Compare to pair renders the cards: comparing with Nothing, the
    ...    month itself or a month with no data never blanks the page, and 0 of 0 setups is not healthy.
    Sign In As    global
    @{months}=    Option Values    select[name="month"]
    ${month}=    Set Variable    ${months}[1]
    FOR    ${compare}    IN    none    ${month}    ${months}[2]    2001-01
        Go To    /?month=${month}&compare=${compare}
        ${errors}=    Count Elements    .notice.error
        Should Be Equal As Integers    ${errors}    0    compare=${compare}
        ${spend}=    Get Text    .card.kpi >> nth=0 >> .val
        Should Not Be Equal    ${spend}    $0    compare=${compare}
        ${picked}=    Run JavaScript    document.querySelector('select[name="month"]').value
        Should Be Equal    ${picked}    ${month}
    END
    Select And Wait For Navigation    select[name="month"]    ${months}[2]
    ${path}=    Current Path
    Should Not Contain    ${path}    compare=${months}[2]    changing the month drops a compare equal to it

The Picked Month Follows To Every Page
    [Documentation]    A month picked on the dashboard stays picked on Products, through Users (no
    ...    Month of its own) and on a setup's page; Back to current month drops it again.
    Sign In As    global
    @{months}=    Option Values    select[name="month"]
    ${older}=    Set Variable    ${months}[2]
    Select And Wait For Navigation    select[name="month"]    ${older}
    Click And Wait For Navigation    nav a[title="Products"]
    ${shown}=    Run JavaScript    document.querySelector('select[name="month"]').value
    Should Be Equal    ${shown}    ${older}    Products
    Click And Wait For Navigation    nav a[href^="/users"]
    ${path}=    Current Path
    Should Contain    ${path}    month=${older}    Users passes the month on
    Click And Wait For Navigation    nav a[href^="/setups"]
    Click And Wait For Navigation    table#t0 tbody a[href^="/setups/"] >> nth=0
    ${shown}=    Run JavaScript    document.querySelector('select[name="month"]').value
    Should Be Equal    ${shown}    ${older}    a setup's page
    ${joined}=    Run JavaScript    (() => { const s = document.querySelector('select[name="month"]').getBoundingClientRect(), b = document.querySelector('a.backcur').getBoundingClientRect(); return Math.abs(s.height - b.height) <= 1 && Math.abs(s.top - b.top) <= 1 && Math.abs(s.right - 1 - b.left) <= 1 })()
    Should Be True    ${joined}    Back to current month is joined to the Month select, at its height
    Click And Wait For Navigation    a.backcur
    ${path}=    Current Path
    Should Not Contain    ${path}    month=
    ${count}=    Count Elements    a.backcur
    Should Be Equal As Integers    ${count}    0
    Click And Wait For Navigation    nav a[title="Products"]
    ${path}=    Current Path
    Should Not Contain    ${path}    month=    the current month carries nothing

Groups Page Shows Members And Admins Without A Month Picker
    [Documentation]    /groups has no Month picker, shows each group's linked members and admins,
    ...    and clicking a group opens its dashboard with the Group filter selected and group details shown.
    Sign In As    global
    Go To    /groups
    ${months}=    Count Elements    select[name="month"]
    Should Be Equal As Integers    ${months}    0    /groups has no Month picker
    ${status}=    Go To    /groups?month=2026-01
    Should Be Equal As Integers    ${status}    200    ?month= on /groups still renders cleanly
    ${mem_links}=    Count Elements    table#t0 tbody td.links-cell a
    Should Be True    ${mem_links} >= 1    each group's members are linked
    ${group}=    Get Text    table#t0 tbody tr td:first-child a >> nth=0
    Click And Wait For Navigation    table#t0 tbody tr td:first-child a >> nth=0
    ${path}=    Current Path
    Should Contain    ${path}    group=${group}
    ${picked}=    Run JavaScript    document.querySelector('form.filters select[name="group"]').value
    Should Be Equal    ${picked}    ${group}    Group filter is selected on the group's dashboard
    ${bar}=    Get Text    .groupbar
    Should Contain    ${bar}    ${group}
    Should Contain    ${bar}    Members:
    Should Contain    ${bar}    Admins:
    ${chips}=    Count Elements    .groupbar button.principal-chip[data-copy-text^="arn:aws:"]
    Should Be True    ${chips} >= 1    global admin gets hover/click-to-copy ARN principal chips
    Go To    /access
    ${access_chips}=    Count Elements    button.principal-chip[data-copy-text^="arn:aws:"]
    Should Be True    ${access_chips} >= 1    /access renders IAM principals as click-to-copy chips
    No Browser Errors

Shared Filters Persist Across Pages Until Cleared
    [Documentation]    Shared filters (group, product, month) stay selected as you move through
    ...    the sidebar to pages that support them, drop unsupported filters cleanly, show the active
    ...    filter bar, and reset everything with Clear filters.
    Sign In As    global
    @{groups}=    Option Values    form.filters select[name="group"]
    ${grp}=    Set Variable    ${groups}[1]
    Select And Wait For Navigation    form.filters select[name="group"]    ${grp}
    @{products}=    Option Values    select[name="product"]
    ${prod}=    Set Variable    ${products}[1]
    Select And Wait For Navigation    select[name="product"]    ${prod}
    ${chips}=    Get Text    .filterbar
    Should Contain    ${chips}    Group:
    Should Contain    ${chips}    ${grp}
    Should Contain    ${chips}    Product:
    Should Contain    ${chips}    ${prod}
    Click And Wait For Navigation    nav a[title="Products"]
    ${path}=    Current Path
    Should Contain    ${path}    group=${grp}
    Should Contain    ${path}    product=${prod}
    ${gval}=    Run JavaScript    document.querySelector('form.filters select[name="group"]').value
    ${pval}=    Run JavaScript    document.querySelector('select[name="product"]').value
    Should Be Equal    ${gval}    ${grp}
    Should Be Equal    ${pval}    ${prod}
    Click And Wait For Navigation    nav a[href^="/setups"]
    ${path}=    Current Path
    Should Contain    ${path}    group=${grp}
    Should Not Contain    ${path}    product=    Setups drops unsupported product filter
    Click And Wait For Navigation    a.filterbar-clear
    ${path}=    Current Path
    Should Not Contain    ${path}    group=
    ${bar_count}=    Count Elements    .filterbar
    Should Be Equal As Integers    ${bar_count}    0
    No Browser Errors

Global Admin Can Preview As Group Admin And Exit
    [Documentation]    A global admin can preview a group's exact group-admin view from /groups,
    ...    sees the persistent banner and scoped navigation/data, and returns to global admin with
    ...    one click on Exit preview.
    Sign In As    global
    Go To    /groups
    ${group}=    Get Text    table#t0 tbody tr td:first-child a >> nth=0
    Click And Wait For Navigation    table#t0 tbody tr td.cell-act button >> nth=0
    ${banner}=    Get Text    .viewas-bar
    Should Contain    ${banner}    Viewing as group admin of
    Should Contain    ${banner}    ${group}
    ${admin_links}=    Count Elements    nav a[href="/access"]
    Should Be Equal As Integers    ${admin_links}    0    admin-only nav hidden in preview
    ${status}=    Go To    /access
    Should Be Equal As Integers    ${status}    403    /access forbidden in group-admin preview
    Go To    /
    Click And Wait For Navigation    .viewas-bar button.viewas-exit
    ${banner_after}=    Count Elements    .viewas-bar
    Should Be Equal As Integers    ${banner_after}    0
    ${status}=    Go To    /access
    Should Be Equal As Integers    ${status}    200    global admin access restored after exit
    No Browser Errors Except Status Pages

Filters Stay In The URL
    Sign In As    global
    Select And Wait For Navigation    select[name="call_region"]    us-east-1
    ${path}=    Current Path
    Should Contain    ${path}    call_region=us-east-1
    ${picked}=    Run JavaScript    document.querySelector('select[name="call_region"]').value
    Should Be Equal    ${picked}    us-east-1
    Select And Wait For Navigation    select[name="account"]    111122223333
    ${path}=    Current Path
    Should Contain    ${path}    account=111122223333
    Click And Wait For Navigation    .card.chart a[href^="/spend?"] >> nth=0
    ${path}=    Current Path
    Should Contain    ${path}    account=111122223333
    Should Contain    ${path}    call_region=us-east-1
    ${kept}=    Run JavaScript    document.querySelector('select[name="call_region"]').value
    Should Be Equal    ${kept}    us-east-1
    Go To    /users
    Select And Wait For Navigation    select[name="account"]    444455556666
    ${path}=    Current Path
    Should Contain    ${path}    account=444455556666
    ${value}=    Run JavaScript    document.querySelector('select[name="account"]').value
    Should Be Equal    ${value}    444455556666
    @{emails}=    Get Texts    table#t0 tbody tr td:first-child
    Should Not Be Empty    ${emails}
    FOR    ${email}    IN    @{emails}
        Should Start With    ${email}    eu
    END

A Setup Has Its Own Page
    Sign In As    global
    Click And Wait For Navigation    table#setups a[href^="/setups/111122223333/dev"]
    ${path}=    Current Path
    Should Start With    ${path}    /setups/111122223333/dev
    ${h1}=    Get Text    h1
    Should Start With    ${h1}    dev
    ${tabs}=    Count Elements    nav.tabs
    Should Be Equal As Integers    ${tabs}    0
    ${crumbs}=    Get Text    .crumbs
    Should Be Equal    ${crumbs}    Setups / dev
    ${charts}=    Charts Should Render
    Should Be Equal As Integers    ${charts}    1
    Page Should Contain    us-west-2
    Wait Until Visible    section#config
    ${cfg}=    Get Text    section#config
    Should Contain    ${cfg}    read by research
    Wait Until Visible    section#users
    Take Screenshot    setup
    Go To    /setups/111122223333/research
    Wait Until Visible    section#config
    ${cfg}=    Get Text    section#config
    Should Contain    ${cfg}    shared with dev

The Regions And Models Pages
    Sign In As    global    /regions
    ${sub}=    Get Text    .titlebar .sub
    Should Contain    ${sub}    the region users call Bedrock from
    ${table}=    Get Text    table#t0
    Should Contain    ${table}    us-east-1
    Should Contain    ${table}    eu-central-1
    Go To    /models
    ${table}=    Get Text    table#t0
    Should Contain    ${table}    claude-sonnet-4-5
    ${current}=    Get Attribute    aside nav a[aria-current="page"]    href
    Should Be Equal    ${current}    /models

Removed Setups Stay Hidden
    [Documentation]    Setups uninstalled or moved in earlier months are a one-off change: the Setups page
    ...    leaves them out with no notice and no option to show them.
    Sign In As    global    /setups
    ${notes}=    Count Elements    .notice.info
    Should Be Equal As Integers    ${notes}    0
    ${boxes}=    Count Elements    input[name="all"]
    Should Be Equal As Integers    ${boxes}    0
    @{defaults}=    Get Texts    form.filters select option[value=""]
    Lists Should Be Equal    ${defaults}    ${{['All', 'All', 'All', 'All']}}    group, account, setup and reporting
    ${table}=    Get Text    table#t0
    Should Not Contain    ${table}    euold
    Should Not Contain    ${table}    apacold

The CLI Hides The Same Removed Setups
    [Documentation]    `bedrock-fleet report` lists what the Setups page lists; only the CLI's --all adds the removed ones.
    ${rc}    ${out}=    Fleet Report
    Should Be Equal As Integers    ${rc}    0    ${out}
    Should Not Contain    ${out}    euold
    Should Contain    ${out}    2 uninstalled or moved setups from earlier months are hidden; --all shows them.
    ${rc}    ${out}=    Fleet Report    --all
    Should Be Equal As Integers    ${rc}    0    ${out}
    Should Contain    ${out}    euold
    Should Contain    ${out}    apacold

A Quiet Setup Isn't Flagged; A Stopped Daily Run Is
    [Documentation]    Stopped usage is judged by when the daily run last wrote the file, not by the last
    ...    charge: research's last charge is 9 days old but its run wrote the file an hour ago. Once its run
    ...    stops (and a manual apply refreshes only the report), `bedrock-fleet report` says so.
    Sign In As    global    /setups
    ${page}=    Run JavaScript    [...document.querySelectorAll('main .notice, main table')].map(e => e.textContent).join(' ')
    Should Not Contain    ${page}    stopped
    ${rc}    ${out}=    Fleet Report
    Should Be Equal As Integers    ${rc}    0    ${out}
    Should Not Contain    ${out}    stopped
    Set Daily Run Of    research    96
    ${rc}    ${out}=    Fleet Report
    Should Be Equal As Integers    ${rc}    0    ${out}
    Should Match Regexp    ${out}    research +.* daily run stopped
    Should Contain    ${out}    daily run stopped: 111122223333/research: the daily run hasn't reported since
    Should Contain    ${out}    came from bedrock-admin apply 1.2.0); check the errors of its daily-run Lambda in that account (CloudWatch log group /aws/lambda/bedrock-monthly-unpause-research)
    [Teardown]    Run Keywords    Set Daily Run Of    research    1    AND    No Browser Errors

Data Gaps Are One Collapsed Notice And The Unbilled Month A Hint
    [Documentation]    On the 1st, before anything of the new month is billed, pages show the month before
    ...    with a muted hint and a link, not a notice box. Setups with missing or stopped daily usage
    ...    are one collapsed warning that lists each setup once, the stopped first, with a link to them.
    Set Daily Run Of    research    96
    Hide Usage Of    eu
    ${now}=    First Of Next Month
    Start Web App    gaps    global    now=${now}
    FOR    ${path}    IN    /    /spend    /products
        Sign In As    gaps    ${path}
        @{hints}=    Get Texts    p.monthhint
        Length Should Be    ${hints}    1    ${path}: one hint
        Should Match Regexp    ${hints}[0]    ^Showing \\w+ \\d{4} · \\w+ \\d{4}'s first numbers arrive on the 2nd.* Show \\w+ \\d{4}$
        ${infos}=    Count Elements    .notice.info
        Should Be Equal As Integers    ${infos}    0    ${path}: the month isn't a notice box
        ${warns}=    Count Elements    .notice.warn
        Should Be Equal As Integers    ${warns}    1    ${path}: one data-gap notice
        ${text}=    Get Text    .notice.warn
        Should Match Regexp    ${text}    Spend for \\w+ \\d{4} is incomplete for 2 setups
        ${open}=    Count Elements    .notice.warn details[open]
        Should Be Equal As Integers    ${open}    0    ${path}: collapsed by default
        @{rows}=    Run JavaScript    [...document.querySelectorAll('.notice.warn li')].map(l => l.textContent)
        Length Should Be    ${rows}    2    ${path}: each setup once
        Should Match Regexp    ${rows}[0]    /research\\)?: the daily run hasn't reported since
        Should Match Regexp    ${rows}[1]    /eu\\)?: sent no usage for this month
        ${href}=    Get Attribute    .notice.warn a    href
        Should Be Equal    ${href}    /setups?reporting=stopped
    END
    [Teardown]    Run Keywords    Stop Web App    gaps    AND    Restore Usage Of    eu
    ...    AND    Set Daily Run Of    research    1    AND    No Browser Errors

CSV Export Follows The Filters
    [Documentation]    No page has a download button; `format=csv` on a page's URL is for scripts.
    Sign In As    global    /setups?account=111122223333
    ${buttons}=    Count Elements    a[download], button:visible:has-text("Show"), button:visible:has-text("Apply")
    Should Be Equal As Integers    ${buttons}    0
    ${csv}=    Fetch CSV
    @{lines}=    Split To Lines    ${csv}
    Length Should Be    ${lines}    3    a header and the account's two setups
    Should Contain    ${lines}[1]    111122223333
    Should Contain    ${lines}[2]    111122223333
    Go To    /setups
    ${csv}=    Fetch CSV
    @{lines}=    Split To Lines    ${csv}
    Length Should Be    ${lines}    5    a header and the four installed setups

The SUSE Logo Fits Each Background
    [Documentation]    The sidebar is dark in both themes, so it has the dark-background chameleon; the
    ...    plain pages switch variants with the theme. The favicon is the light-background one.
    Sign In As    global
    FOR    ${theme}    IN    light    dark
        Run JavaScript    document.documentElement.setAttribute('data-theme', '${theme}')
        @{logos}=    Visible Logos
        Lists Should Be Equal    ${logos}    ${{['suse-chameleon-dark.svg', 'suse-chameleon-light.svg']}}
    END
    Go To    /signed-out
    Run JavaScript    document.documentElement.setAttribute('data-theme', 'light')
    @{logos}=    Visible Logos
    Lists Should Be Equal    ${logos}    ${{['suse-chameleon-light.svg', 'suse-chameleon-light.svg']}}
    Run JavaScript    document.documentElement.setAttribute('data-theme', 'dark')
    @{logos}=    Visible Logos
    Lists Should Be Equal    ${logos}    ${{['suse-chameleon-dark.svg', 'suse-chameleon-light.svg']}}

The Sidebar Collapses To A Rail And Remembers It
    [Documentation]    The account sits at the foot of the sidebar; the toggle leaves icons only,
    ...    kept across pages, with the labels still there for screen readers and tooltips.
    Sign In As    global    /setups
    ${asof}=    Get Text    .acct .asof
    Should Match Regexp    ${asof}    ^Updated (\\d+ \\w+ )?\\d\\d:\\d\\d UTC$
    ${lines}=    Run JavaScript    Math.round(document.querySelector('.acct .asof').getBoundingClientRect().height)
    Should Be True    ${lines} <= 20    the freshness line does not wrap (${lines}px)
    ${foot}=    Count Elements    main .hint:has-text("Last report received")
    Should Be Equal As Integers    ${foot}    0    freshness is shown once, in the sidebar
    ${expanded}=    Get Attribute    \#rail    aria-expanded
    Should Be Equal    ${expanded}    true
    ${wide}=    Run JavaScript    document.querySelector('aside').getBoundingClientRect().width
    Click    \#rail
    ${expanded}=    Get Attribute    \#rail    aria-expanded
    Should Be Equal    ${expanded}    false
    ${narrow}=    Run JavaScript    document.querySelector('aside').getBoundingClientRect().width
    Should Be True    ${narrow} < 80 < ${wide}    the rail is ${narrow}px, the sidebar ${wide}px
    ${labels}=    Run JavaScript    [...document.querySelectorAll('aside nav a .lbl, .acct .user')].filter(e => e.getBoundingClientRect().width > 1).length
    Should Be Equal As Integers    ${labels}    0    the rail shows icons only
    ${tip}=    Get Attribute    aside nav a[href="/regions"]    title
    Should Be Equal    ${tip}    Regions
    Click And Wait For Navigation    aside nav a[href="/regions"]
    ${path}=    Current Path
    Should Be Equal    ${path}    /regions
    ${rail}=    Run JavaScript    document.documentElement.classList.contains('rail')
    Should Be True    ${rail}    the rail is kept across pages
    Buttons Should Be Readable    4.5
    Click    .acct summary
    ${expanded}=    Get Attribute    .acct summary    aria-expanded
    Should Be Equal    ${expanded}    true
    ${menu}=    Run JavaScript    (r => r.width > 200 && r.left >= document.querySelector('aside').getBoundingClientRect().right)(document.querySelector('.acct .menu').getBoundingClientRect())
    Should Be True    ${menu}    the rail's avatar opens the menu beside the rail
    Press Key    Escape
    ${expanded}=    Get Attribute    .acct summary    aria-expanded
    Should Be Equal    ${expanded}    false
    ${focus}=    Run JavaScript    document.activeElement === document.querySelector('.acct summary')
    Should Be True    ${focus}    Esc gives the focus back to the account button
    Click    \#rail
    ${expanded}=    Get Attribute    \#rail    aria-expanded
    Should Be Equal    ${expanded}    true
    No Browser Errors

The Theme Toggle Remembers Dark
    [Documentation]    The theme is picked in the account menu: Light, Dark, or the system's.
    Sign In As    global
    ${theme}=    Run JavaScript    document.documentElement.getAttribute('data-theme')
    Should Be Equal    ${theme}    ${None}
    Click    .acct summary
    ${pressed}=    Get Attribute    [data-theme-pick="system"]    aria-pressed
    Should Be Equal    ${pressed}    true
    ${docs}=    Get Attribute    .acct .menu a.item[href$="fleet-web-guide.md"]    href
    ${profile}=    Count Elements    .acct .menu a.item[href="/profile"]
    Should Be Equal As Integers    ${profile}    1
    Should End With    ${docs}    /fleet-web-guide.md
    Click    [data-theme-pick="dark"]
    ${theme}=    Run JavaScript    document.documentElement.getAttribute('data-theme')
    Should Be Equal    ${theme}    dark
    Reload Page
    ${theme}=    Run JavaScript    document.documentElement.getAttribute('data-theme')
    Should Be Equal    ${theme}    dark
    ${bg}=    Run JavaScript    getComputedStyle(document.body).backgroundColor
    ${light}=    Evaluate    ['rgb(255, 255, 255)']
    Should Not Contain    ${light}    ${bg}
    Charts Should Render
    Take Screenshot    dashboard-dark
    Click    .acct summary
    Click    [data-theme-pick="system"]
    ${theme}=    Run JavaScript    document.documentElement.getAttribute('data-theme') + ' ' + localStorage.getItem('theme')
    Should Be Equal    ${theme}    null null    System follows the browser again

Filter Controls Line Up And Buttons Are Readable In Both Themes
    Sign In As    global
    @{pages}=    Create List    /    /setups    /setups/111122223333/dev    /users    /products
    ...    /spend    /spend?by=month    /regions    /models    /groups    /access    /audit
    FOR    ${theme}    IN    light    dark
        FOR    ${path}    IN    @{pages}
            Go To    ${path}
            Run JavaScript    document.documentElement.setAttribute('data-theme', '${theme}')
            ${forms}=    Count Elements    form.filters
            IF    ${forms}    Filter Controls Should Line Up
            Buttons Should Be Readable    4.5
        END
    END
    No Browser Errors

Notices Look The Same On Every Page
    [Documentation]    Notes use the one notice component under the filters; columns explain themselves
    ...    in an info button's tooltip, by keyboard too.
    Sign In As    global
    @{pages}=    Create List    /    /setups    /setups/111122223333/dev    /users    /users?account=111122223333
    ...    /products    /spend    /spend?by=month    /regions    /models    /groups    /access    /audit
    FOR    ${path}    IN    @{pages}
        Go To    ${path}
        Notices Should Be Shared
    END
    Go To    /users
    @{emails}=    Table Column    Email
    Should Not Be Empty    ${emails}
    Go To    /products?month=1999-01
    ${kinds}=    Notices Should Be Shared
    Should Contain    ${kinds}    info
    Go To    /setups?account=12
    ${kinds}=    Notices Should Be Shared
    Should Contain    ${kinds}    error
    Go To    /groups
    ${help}=    Column Help    Spend (USD)
    Should Contain    ${help}    a setup in two groups counts in both
    Go To    /setups
    ${help}=    Column Help    Forecast
    Should Contain    ${help}    pace of the complete days
    ${path}=    Current Path
    Should Not Contain    ${path}    sort=    the info button doesn't sort
    Go To    /
    ${help}=    Column Help    Spend    table#setups
    Should Contain    ${help}    daily usage file
    No Browser Errors Except Status Pages

Filters Apply On Change And Offer Only Known Values
    [Documentation]    No Show button: a filter applies when it changes. Accounts, setup IDs,
    ...    products and months are picked from lists of what the admin may see.
    Sign In As    global    /setups
    ${shown}=    Run JavaScript    [...document.querySelectorAll('form.filters button, form.filters select[name=sort]')].filter(e => e.offsetParent).length
    Should Be Equal As Integers    ${shown}    0    no Show button and no Sort select (headers sort)
    @{accounts}=    Option Values    select[name="account"]
    Lists Should Be Equal    ${accounts}    ${{['', '111122223333', '444455556666', '777788889999']}}
    Select And Wait For Navigation    select[name="account"]    444455556666
    ${path}=    Current Path
    Should Contain    ${path}    account=444455556666
    @{ids}=    Run JavaScript    [...document.querySelectorAll('select[name=id] option:not([hidden])')].map(o => o.value)
    Lists Should Be Equal    ${ids}    ${{['', 'eu', 'euold']}}    the ID list follows the account
    Select And Wait For Navigation    select[name="id"]    eu
    @{rows}=    Table Column    Setup
    Length Should Be    ${rows}    1
    Select And Wait For Navigation    select[name="account"]    111122223333
    ${path}=    Current Path
    Should Not Contain    ${path}    id=eu    an ID the new account lacks goes back to All
    ${focused}=    Run JavaScript    document.activeElement.name
    Should Be Equal    ${focused}    account
    Go To    /products
    @{products}=    Option Values    select[name="product"]
    Should Not Be Empty    ${products}
    Select And Wait For Navigation    select[name="product"]    ${products}[1]
    ${path}=    Current Path
    Should Contain    ${path}    product=${products}[1]
    @{months}=    Option Values    select[name="month"]
    Select And Wait For Navigation    select[name="month"]    ${months}[1]
    ${path}=    Current Path
    Should Contain    ${path}    month=${months}[1]
    Sign In As    group    /setups
    ${accounts}=    Count Elements    select[name="account"]
    Should Be Equal As Integers    ${accounts}    0    a group admin of one account has no Account list
    @{ids}=    Option Values    select[name="id"]
    Should Not Contain    ${ids}    eu
    No Browser Errors

Column Headers Sort The Tables
    Sign In As    global    /setups
    ${active}=    Get Attribute    table#t0 th:has-text("Spend")    aria-sort
    Should Be Equal    ${active}    descending    spend, largest first, is the default
    @{spend}=    Table Column    Spend
    Numbers Should Be Sorted    ${spend}    desc
    Click And Wait For Navigation    table#t0 th a.sorter:has-text("Setup")
    ${path}=    Current Path
    Should Contain    ${path}    sort=setup
    @{ids}=    Table Column    Setup
    ${sorted}=    Evaluate    sorted($ids, key=str.lower)
    Lists Should Be Equal    ${ids}    ${sorted}    text sorts A to Z first
    Click And Wait For Navigation    table#t0 th a.sorter:has-text("Setup")
    ${path}=    Current Path
    Should Contain    ${path}    dir=desc
    @{desc}=    Table Column    Setup
    ${reversed}=    Evaluate    sorted($ids, key=str.lower, reverse=True)
    Lists Should Be Equal    ${desc}    ${reversed}
    ${csv}=    Fetch CSV
    @{lines}=    Split To Lines    ${csv}
    ${rows}=    Get Length    ${lines}
    FOR    ${i}    IN RANGE    1    ${rows}
        ${id}=    Evaluate    $desc[$i - 1].splitlines()[0]    # the cell is the ID over its account
        Should Contain    ${lines}[${i}]    ,${id},    the CSV follows the table's order
    END
    Select And Wait For Navigation    select[name="account"]    111122223333
    ${path}=    Current Path
    Should Contain    ${path}    dir=desc    the filters keep the order
    Go To    /regions
    Click And Wait For Navigation    table#t0 th a.sorter:has-text("Spend")
    @{spend}=    Table Column    Spend
    Numbers Should Be Sorted    ${spend}    desc
    Click And Wait For Navigation    table#t0 th a.sorter:has-text("Spend")
    @{spend}=    Table Column    Spend
    Numbers Should Be Sorted    ${spend}    asc
    ${status}=    Go To    /setups?sort=nope
    Should Be Equal As Integers    ${status}    400
    Go To    /
    Click    table#setups th:has-text("Users")
    @{users}=    Table Column    Users    table#setups
    Numbers Should Be Sorted    ${users}    desc    # the dashboard sorts in the page, numbers largest first
    Sign In As    group    /setups?sort=setup&dir=desc
    @{ids}=    Table Column    Setup
    FOR    ${id}    IN    @{ids}
        Should Contain    ${id}    111122223333    a group admin's sorted table is still only their group
    END
    No Browser Errors Except Status Pages

Time Tables List The Newest First
    [Documentation]    The chart tables and the day and month pages list the newest period first; the charts stay
    ...    oldest to newest, and the model names in the ranking table stay on one line.
    Sign In As    global
    ${trend}=    Run Javascript    [...document.querySelectorAll('[data-chart=trend] tbody tr')].map(r => r.cells[0].dataset.v)
    ${sorted}=    Evaluate    sorted($trend, reverse=True)
    Should Be Equal    ${trend}    ${sorted}
    ${now}=    Evaluate    datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m')    modules=datetime
    Should Be Equal    ${trend}[0]    ${now}    the current month on top
    ${days}=    Run Javascript    [...document.querySelectorAll('[data-chart=spend] tbody tr')].map(r => +r.cells[0].textContent)
    ${sorted}=    Evaluate    sorted($days, reverse=True)
    Should Be Equal    ${days}    ${sorted}
    ${sort}=    Get Attribute    [data-chart=trend] th >> nth=0    aria-sort
    Should Be Equal    ${sort}    descending
    # The ranking: periods newest first, left to right; rows by the newest period's rank.
    ${heads}=    Run Javascript    [...document.querySelectorAll('table[data-for="monthly-rank"] thead th')].slice(1).map(c => c.textContent.trim())
    ${chart}=    Run Javascript    JSON.parse(document.getElementById('dash-data').textContent).monthly.periods
    ${short}=    Evaluate    [__import__('datetime').date(int(m[:4]), int(m[5:]), 1).strftime('%b %Y') for m in reversed($chart)]
    Should Be Equal    ${heads}    ${short}
    ${ranks}=    Run Javascript    [...document.querySelectorAll('table[data-for="monthly-rank"] tbody tr')].map(r => r.cells[1].textContent.trim()).filter(v => v !== '—').map(v => +v.slice(1))
    ${sorted}=    Evaluate    sorted($ranks)
    Should Be Equal    ${ranks}    ${sorted}
    Should Be Equal As Integers    ${ranks}[0]    1
    # The table view follows the period and metric; long model names don't wrap.
    Click    [data-chart=rank] .seg[data-view] button[data-v=table]
    Click    [data-chart=rank] .seg[data-metric] button[data-v=spend]
    ${shown}=    Run Javascript    [...document.querySelectorAll('[data-chart=rank] table[data-for]')].filter(t => !t.hidden).map(t => t.dataset.for)
    Should Be Equal    ${shown}    ${{['monthly-spend']}}
    ${wrap}=    Run Javascript    getComputedStyle(document.querySelector('table[data-for="monthly-spend"] tbody td')).whiteSpace + ' ' + getComputedStyle(document.querySelector('table[data-for="monthly-spend"] tbody td')).position
    Should Be Equal    ${wrap}    nowrap sticky
    Go To    /spend?by=month
    ${months}=    Table Column    Month
    ${sorted}=    Evaluate    sorted($months, reverse=True)
    Should Be Equal    ${months}    ${sorted}
    ${sort}=    Get Attribute    table#t0 th >> nth=0    aria-sort
    Should Be Equal    ${sort}    descending
    Go To    /spend?by=day
    ${dates}=    Table Column    Date
    ${sorted}=    Evaluate    sorted($dates, reverse=True)
    Should Be Equal    ${dates}    ${sorted}

Top Bar Search Opens What It Finds In Scope
    [Documentation]    Ctrl+K opens the search; Enter opens the result; Esc closes it; a group admin finds only their own.
    Sign In As    global
    Wait Until Visible    \#find-open
    Press Key    Control+k
    Wait Until Visible    \#find-q
    Fill    \#find-q    dev-user01@
    Wait Until Visible    \#find-list li
    ${kind}=    Get Text    \#find-list li >> nth=0 >> .k
    Should Be Equal    ${kind}    User    ignore_case=True
    ${active}=    Get Attribute    \#find-q    aria-activedescendant
    Should Be Equal    ${active}    find-o0
    Press Key And Wait For Navigation    Enter
    ${path}=    Current Path
    Should Start With    ${path}    /users?account=111122223333&id=
    ${shown}=    Run JavaScript    [...document.querySelectorAll("table[data-table] tbody tr")].filter(r => !r.hidden && r.textContent.includes("dev-user01@")).length
    Should Be True    ${shown} > 0    the user's row is on the page
    Press Key    Control+k
    Wait Until Visible    \#find-q
    Press Key    Escape
    ${open}=    Run JavaScript    document.getElementById("find").open
    Should Not Be True    ${open}
    ${chip}=    Get Text    .scope >> span[aria-hidden=true]
    Should Be Equal    ${chip}    Global admin
    ${crumbs}=    Get Text    .crumbs
    Should Be Empty    ${crumbs}    top-level pages have no breadcrumbs; the sidebar and H1 name the page
    # In-app back/forward navigation sits on the left of the top bar, stays within visited pages, and tracks disabled states.
    Wait Until Visible    \#histnav
    ${nav_on_left}=    Run JavaScript    document.getElementById("histnav").getBoundingClientRect().left < document.querySelector(".topr").getBoundingClientRect().left
    Should Be True    ${nav_on_left}    back/forward navigator should be at the left start of the top bar
    ${before_nav}=    Run JavaScript    location.pathname + location.search
    Click And Wait For Navigation    nav a[href^="/setups"]
    Click And Wait For Navigation    nav a[href^="/users"]
    Reload Page
    Wait Until Visible    \#histnav
    ${fwd_disabled}=    Run JavaScript    document.getElementById("hist-fwd").disabled
    Should Be True    ${fwd_disabled}    forward is disabled at the end of history
    ${back_disabled}=    Run JavaScript    document.getElementById("hist-back").disabled
    Should Not Be True    ${back_disabled}    back stays enabled after a reload
    Click And Wait For Navigation    \#hist-back
    ${path}=    Current Path
    Should Start With    ${path}    /setups
    Click And Wait For Navigation    \#hist-back
    ${back_path}=    Run JavaScript    location.pathname + location.search
    Should Be Equal    ${back_path}    ${before_nav}
    ${fwd_disabled}=    Run JavaScript    document.getElementById("hist-fwd").disabled
    Should Not Be True    ${fwd_disabled}    forward is enabled after going back
    Click And Wait For Navigation    \#hist-fwd
    ${path}=    Current Path
    Should Start With    ${path}    /setups
    Sign In As    group
    Wait Until Visible    \#histnav
    ${back_disabled}=    Run JavaScript    document.getElementById("hist-back").disabled
    ${fwd_disabled}=    Run JavaScript    document.getElementById("hist-fwd").disabled
    Should Be True    ${back_disabled}    back is disabled on the first page after a fresh sign-in
    Should Be True    ${fwd_disabled}    forward is disabled on the first page after a fresh sign-in
    ${chip}=    Get Text    .scope >> span[aria-hidden=true]
    Should Be Equal    ${chip}    Group: platform-team
    Wait Until Visible    \#find-open
    Click    \#find-open
    Fill    \#find-q    platform
    Wait Until Visible    \#find-list li
    Fill    \#find-q    apac
    ${hits}=    Count Elements    \#find-list li
    Should Be Equal As Integers    ${hits}    0    another group's account
    ${hint}=    Get Text    \#find-hint
    Should Be Equal    ${hint}    Nothing in your scope matches.
    No Browser Errors

Needs Attention Counts And Links To The Rows
    [Documentation]    The bell's count adds up its items, each opens its filtered page, and a group admin sees only theirs.
    Sign In As    global
    ${badge}=    Get Text    \#attn .badge
    Click    \#attn summary
    @{items}=    Get Texts    \#attn li
    ${sum}=    Evaluate    sum(int(i.split()[0]) for i in $items)
    Should Be Equal As Integers    ${badge}    ${sum}
    Click And Wait For Navigation    \#attn a[href="/setups?reporting=stale"]
    ${rows}=    Count Elements    table#t0 tbody tr
    Should Be Equal As Integers    ${rows}    1
    Page Should Contain    apac
    Click    \#attn summary
    Click And Wait For Navigation    \#attn a[href="/users?status=paused"]
    @{emails}=    Table Column    Email
    Should Contain    ${emails}    dev-user01@example.com
    Sign In As    group
    ${stale}=    Count Elements    \#attn a[href="/setups?reporting=stale"]
    Should Be Equal As Integers    ${stale}    0    apac is another group's
    ${paused}=    Count Elements    \#attn a[href="/users?status=paused"]
    Should Be Equal As Integers    ${paused}    1
    No Browser Errors

Spend Over Time Has A Chart Over Its Table
    [Documentation]    Days and months are one page; the old pages redirect with their query.
    Sign In As    global
    Click And Wait For Navigation    nav[aria-label=Main] a[href="/spend"]
    ${path}=    Current Path
    Should Be Equal    ${path}    /spend
    Charts Should Render
    ${drawn}=    Count Elements    .chart.drawn[data-chart=spend]
    Should Be Equal As Integers    ${drawn}    1
    ${rows}=    Count Elements    table#t0 tbody tr
    Should Be True    ${rows} > 0
    Click    .chart[data-chart=spend] .seg[data-mode] button[data-v=cumulative]
    ${pressed}=    Get Attribute    .chart[data-chart=spend] .seg[data-mode] button[data-v=cumulative]    aria-pressed
    Should Be Equal    ${pressed}    true
    Click And Wait For Navigation    nav.seg >> text=Month
    ${path}=    Current Path
    Should Start With    ${path}    /spend?by=month
    Charts Should Render
    ${head}=    Get Text    table#t0 th
    Should Start With    ${head}    Month
    @{months}=    Option Values    select[name="month"]
    Go To    /days?month=${months}[1]
    ${path}=    Current Path
    Should Be Equal    ${path}    /spend?by=day&month=${months}[1]
    Go To    /months
    ${path}=    Current Path
    Should Be Equal    ${path}    /spend?by=month
    ${current}=    Get Attribute    nav[aria-label=Main] a[href="/spend"]    aria-current
    ${label}=    Get Text    nav[aria-label=Main] a[href="/spend"] .lbl
    Should Be Equal    ${label}    Spend
    Should Be Equal    ${current}    page
    Go To    /
    Click And Wait For Navigation    .chart[data-chart=trend] .tools a >> text=View all
    ${path}=    Current Path
    Should Start With    ${path}    /spend?by=month
    No Browser Errors

Chart And Table Toggles Match Visible Content
    [Documentation]    Every chart card with a Chart/Table toggle renders its SVG when Chart is active,
    ...    switches to the fallback table when Table is clicked, and restores the chart when Chart is
    ...    clicked again — across Overview, Setup detail, and My usage.
    Sign In As    global
    FOR    ${url}    IN    /    /setups/111122223333/dev
        Go To    ${url}
        Charts Should Render
        ${cards}=    Count Elements    .card.chart:has([data-view])
        Should Be True    ${cards} > 0
        FOR    ${i}    IN RANGE    ${cards}
            ${sel}=    Set Variable    .card.chart:has([data-view]) >> nth=${i}
            ${c_pressed}=    Get Attribute    ${sel} >> [data-view] button[data-v=chart]    aria-pressed
            Should Be Equal    ${c_pressed}    true
            ${plot_vis}=    Run Javascript    getComputedStyle(document.querySelectorAll('.card.chart:has([data-view])')[${i}].querySelector('.plot')).display !== 'none'
            Should Be True    ${plot_vis}    plot should be visible when Chart is active
            Click    ${sel} >> [data-view] button[data-v=table]
            ${t_pressed}=    Get Attribute    ${sel} >> [data-view] button[data-v=table]    aria-pressed
            Should Be Equal    ${t_pressed}    true
            ${fb_vis}=    Run Javascript    getComputedStyle(document.querySelectorAll('.card.chart:has([data-view])')[${i}].querySelector('.fallback')).display !== 'none'
            Should Be True    ${fb_vis}    fallback table should be visible when Table is active
            Click    ${sel} >> [data-view] button[data-v=chart]
            ${c_pressed2}=    Get Attribute    ${sel} >> [data-view] button[data-v=chart]    aria-pressed
            Should Be Equal    ${c_pressed2}    true
        END
    END
    No Browser Errors

Month Names Under The Trend Bars Never Overlap
    [Documentation]    The dashboard's trend card is narrow: labels thin out to fit its width, at any
    ...    device pixel ratio, and follow a resize. The month shown keeps its name.
    Sign In As    global    scale=2
    FOR    ${width}    IN    390    1440    1800    1107
        Set Viewport Size    ${width}    900
        Sleep    0.5s    the charts redraw 150 ms after a resize
        @{labels}=    Axis Labels Should Not Overlap
        ${shown}=    Run Javascript    JSON.parse(document.getElementById('dash-data').textContent).trend.at(-1).month
        ${name}=    Evaluate    datetime.date.fromisoformat($shown + "-01").strftime("%b")
        Should Be Equal    ${labels}[-1]    ${name}    the month shown is named at ${width} px
    END
    Set Viewport Size    1440    900

Dashboard Cards Link To Their Rows
    [Documentation]    Each card opens the page and filter behind its number; a group admin stays in scope.
    Sign In As    global
    ${label}=    Get Attribute    .card.kpi >> nth=2 >> a.cardlink    aria-label
    Should Be Equal    ${label}    View active users
    Click And Wait For Navigation    .card.kpi >> nth=2
    ${path}=    Current Path
    Should Be Equal    ${path}    /users?status=active
    ${active}=    Count Elements    table#t0 tbody tr
    Should Be True    ${active} > 20    active users of every account, with no account picked
    Go To    /
    Click And Wait For Navigation    .card.kpi >> nth=4
    ${path}=    Current Path
    Should Be Equal    ${path}    /users?dir=desc&sort=limit-used&status=paused%2Cnear
    @{emails}=    Table Column    Email
    Should Contain    ${emails}    dev-user01@example.com    the paused user
    @{used}=    Table Column    Limit used
    Numbers Should Be Sorted    ${used}    desc
    ${picked}=    Get Attribute    select[name="status"] option[selected]    value
    Should Be Equal    ${picked}    paused,near
    Go To    /
    Click And Wait For Navigation    .card.kpi >> nth=3 >> a.sublink
    ${path}=    Current Path
    Should Be Equal    ${path}    /setups?reporting=stale
    ${rows}=    Count Elements    table#t0 tbody tr
    Should Be Equal As Integers    ${rows}    1
    Page Should Contain    apac
    Go To    /
    Click And Wait For Navigation    .card.kpi >> nth=1
    ${path}=    Current Path
    Should Be Equal    ${path}    /setups?sort=forecast
    Sign In As    group
    Click And Wait For Navigation    .card.kpi >> nth=4
    @{accounts}=    Table Column    Account
    Should Not Be Empty    ${accounts}
    FOR    ${acc}    IN    @{accounts}
        Should Contain    ${acc}    111122223333
    END
    Go To    /
    ${hint}=    Get Text    .card.kpi >> nth=4 >> .hint
    Should Not Contain    ${hint}    eu-products    a group admin sees only their own groups

A Group Admin Sees Only Their Group
    Sign In As    group
    ${scope}=    Get Text    .acct .role
    Should Be Equal    ${scope}    Group admin: platform-team
    ${admin}=    Count Elements    aside nav a[href="/access"], aside nav a[href="/audit"]
    Should Be Equal As Integers    ${admin}    0
    ${picker}=    Count Elements    select[name="group"]
    Should Be Equal As Integers    ${picker}    0    one group: nothing to pick
    Set Viewport Size    1107    800
    Go To    /
    ${overflow}=    Run JavaScript    [...document.querySelectorAll('.card table.fit')].filter(t => t.getBoundingClientRect().right > t.closest('.card').getBoundingClientRect().right + 1).length
    Should Be Equal As Integers    ${overflow}    0    Top models fits its card, cutting long model names
    Set Viewport Size    1440    900
    @{accounts}=    Get Texts    table#setups tbody tr td:nth-child(2)
    Length Should Be    ${accounts}    2
    FOR    ${acc}    IN    @{accounts}
        Should Contain    ${acc}    111122223333
    END
    Charts Should Render
    Take Screenshot    group-dashboard
    ${status}=    Go To    /setups?account=444455556666
    Should Be Equal As Integers    ${status}    400    another group's account is refused, not shown empty
    ${err}=    Get Text    .notice.error
    Should Contain    ${err}    444455556666
    ${status}=    Go To    /setups/444455556666/eu
    Should Be Equal As Integers    ${status}    404
    ${status}=    Go To    /access
    Should Be Equal As Integers    ${status}    403
    ${status}=    Go To    /audit
    Should Be Equal As Integers    ${status}    403
    No Browser Errors Except Status Pages

An Account Admin Sees Only Their Account
    [Documentation]    A role mapped to an account (_accounts/) sees that account's setups and
    ...    their users, without the groups, access and sign-ins pages; other accounts are refused.
    Sign In As    account
    ${role}=    Get Text    .acct .role
    Should Be Equal    ${role}    Account admin: apac (777788889999)
    ${chip}=    Get Text    .scope >> span[aria-hidden=true]
    Should Be Equal    ${chip}    Account: apac (777788889999)
    ${nav}=    Count Elements    aside nav a[href="/groups"], aside nav a[href="/access"], aside nav a[href="/audit"]
    Should Be Equal As Integers    ${nav}    0
    ${cards}=    Count Elements    h3:text-is("By group")
    Should Be Equal As Integers    ${cards}    0
    Charts Should Render
    Go To    /setups
    ${picker}=    Count Elements    select[name="account"], select[name="group"]
    Should Be Equal As Integers    ${picker}    0    one account: nothing to pick
    @{setups}=    Table Column    Setup
    Length Should Be    ${setups}    1    apac; the setup moved out of it is hidden
    FOR    ${sid}    IN    @{setups}
        Should Match Regexp    ${sid}    ^apac
    END
    Go To    /users
    @{accounts}=    Table Column    Account
    Should Not Be Empty    ${accounts}
    FOR    ${acc}    IN    @{accounts}
        Should Contain    ${acc}    777788889999
    END
    Take Screenshot    account-users
    ${status}=    Go To    /setups?account=111122223333
    Should Be Equal As Integers    ${status}    400
    ${status}=    Go To    /setups/111122223333/dev
    Should Be Equal As Integers    ${status}    404
    FOR    ${page}    IN    /groups    /access    /audit
        ${status}=    Go To    ${page}
        Should Be Equal As Integers    ${status}    403
    END
    No Browser Errors Except Status Pages

An Account Admin Of One Setup Sees Only That Setup
    [Documentation]    A role mapped to one setup of an account (setups in _accounts/) sees
    ...    that setup and its users, never the account's other setups.
    Sign In As    setup
    ${chip}=    Get Text    .scope >> span[aria-hidden=true]
    Should Be Equal    ${chip}    Setup: 444455556666/eu
    Go To    /setups
    @{setups}=    Table Column    Setup
    Length Should Be    ${setups}    1
    Should Start With    ${setups}[0]    eu\n
    Go To    /users
    @{ids}=    Table Column    ID
    Should Not Be Empty    ${ids}
    FOR    ${sid}    IN    @{ids}
        Should Be Equal    ${sid}    eu
    END
    ${status}=    Go To    /setups/444455556666/euold
    Should Be Equal As Integers    ${status}    404    the account's other setup
    ${status}=    Go To    /setups?id=euold
    Should Be Equal As Integers    ${status}    400
    ${body}=    Run JavaScript    fetch("/api/search").then(r => r.text())
    Should Contain    ${body}    "eu"
    Should Not Contain    ${body}    euold    the search index has only the setup
    No Browser Errors Except Status Pages

Sign-Ins Filter And Page
    [Documentation]    The Sign-ins page filters by event, role, person and dates, picked from the log
    ...    and kept in the URL, and pages through 100 events at a time, newest first. Refused
    ...    sign-ins show as denied. The access page links each person to their sign-ins.
    Add Sign Ins    global    150
    Sign In As    global    /audit
    @{events}=    Option Values    select[name="event"]
    Should Contain    ${events}    denied
    @{people}=    Option Values    select[name="person"]
    Should Contain    ${people}    mallory@example.com
    ${rows}=    Count Elements    table#audit-t tbody tr
    Should Be Equal As Integers    ${rows}    100
    ${pager}=    Get Text    .pager span
    Should Be Equal    ${pager}    Showing 1–100
    Click And Wait For Navigation    .pager a[rel="next"]
    ${path}=    Current Path
    Should Be Equal    ${path}    /audit?page=2
    ${pager}=    Get Text    .pager span
    Should Match Regexp    ${pager}    ^Showing 101–1[0-9][0-9]$
    ${next}=    Count Elements    .pager a[rel="next"]
    Should Be Equal As Integers    ${next}    0    the last page
    Go To    /audit
    Select And Wait For Navigation    select[name="event"]    denied
    ${path}=    Current Path
    Should Be Equal    ${path}    /audit?event=denied    empty filters stay out of the URL
    @{tags}=    Get Texts    table#audit-t tbody td:nth-child(2)
    Length Should Be    ${tags}    50
    FOR    ${t}    IN    @{tags}
        Should Be Equal    ${t}    denied    ignore_case=True
    END
    ${bad}=    Count Elements    table#audit-t tbody .tag.bad
    Should Be Equal As Integers    ${bad}    50    refused sign-ins stand out
    ${tip}=    Get Attribute    table#audit-t tbody td:nth-child(6) >> nth=0    title
    Should Contain    ${tip}    forwarded for    the raw addresses are in the tooltip
    Select And Wait For Navigation    select[name="role"]    group
    ${path}=    Current Path
    Should Be Equal    ${path}    /audit?event=denied&role=group
    ${empty}=    Get Text    table#audit-t tbody td.empty
    Should Be Equal    ${empty}    No sign-ins match these filters.
    Set Viewport Size    390    800
    ${off}=    Run JavaScript    (() => { const m = document.querySelector('table#audit-t td.empty > span').getBoundingClientRect(), b = document.querySelector('table#audit-t').closest('.scroll').getBoundingClientRect(); return m.left < b.left - 1 || m.right > b.right + 1; })()
    Should Not Be True    ${off}    in a narrow window, an empty table's message stays in view
    Set Viewport Size    1440    900
    Go To    /audit?role=group
    @{emails}=    Get Texts    table#audit-t tbody td:nth-child(3)
    Should Not Be Empty    ${emails}
    FOR    ${e}    IN    @{emails}
        Should Be Equal    ${e}    pat@example.com
    END
    ${day}=    Set Variable    ${{ (datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(days=2)).date().isoformat() }}
    Go To    /audit?from=${day}&to=${day}
    @{times}=    Get Texts    table#audit-t tbody td:nth-child(1)
    Length Should Be    ${times}    24    one whole day of hourly events
    FOR    ${t}    IN    @{times}
        Should Start With    ${t}    ${day}
    END
    ${status}=    Go To    /audit?event=nope
    Should Be Equal As Integers    ${status}    400
    Set Viewport Size    1107    800
    Go To    /access
    ${wrapped}=    Run JavaScript    [...document.querySelectorAll('.chips code, #access-groups td.key a')].filter(c => c.getClientRects().length > 1 || c.getBoundingClientRect().height > 30).length
    Should Be Equal As Integers    ${wrapped}    0    account IDs, roles and group names stay on one line
    ${cut}=    Run JavaScript    [...document.querySelectorAll('.chips code')].filter(c => c.scrollWidth > c.clientWidth && c.title !== c.textContent).length
    Should Be Equal As Integers    ${cut}    0    a cut chip has its full value in the tooltip
    Set Viewport Size    1440    900
    Click And Wait For Navigation    table#access-people a[href="/audit?person=mallory%40example.com"]
    ${person}=    Run JavaScript    document.querySelector('select[name="person"]').value
    Should Be Equal    ${person}    mallory@example.com
    @{emails}=    Get Texts    table#audit-t tbody td:nth-child(3)
    FOR    ${e}    IN    @{emails}
        Should Be Equal    ${e}    mallory@example.com
    END
    Take Screenshot    audit
    No Browser Errors Except Status Pages

AWS Sign-In Gives Each Level Its Scope
    [Documentation]    bedrock-fleet web login signs a GetCallerIdentity request with the person's AWS
    ...    credentials; the app checks it with STS (here a fake) and the browser opens the one-time
    ...    link it prints. The role decides the access: a global admin role (glob), a group's reader,
    ...    an account's or a setup's role, a Bedrock user's personal role (My usage) or none.
    [Template]    Signing In With AWS Shows
    AKIDGLOBAL     Global admin                       /
    AKIDGROUP      Group admin: platform-team         /
    AKIDACCOUNT    Account admin: apac (777788889999)    /
    AKIDSETUP      Account admin: 444455556666/eu     /
    AKIDUSER       My usage                           /me
    AKIDNONE       No access                          /

The AWS Sign-In Link Works Once
    [Documentation]    The link holds a one-time code: a second use, or an unknown key, signs nobody in.
    ${code}    ${out}=    Web Login    aws    AKIDGLOBAL
    Should Be Equal As Integers    ${code}    0
    Should Contain    ${out}    Signed in as arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c/achen@example.com
    Should Contain    ${out}    Access: global
    ${link}=    Get Regexp Matches    ${out}    https?://\\S+/login/aws\\?code=\\S+
    Sign In With AWS    first    aws    AKIDGROUP
    ${status}=    Open Link Again    ${link}[0]
    Should Be Equal As Integers    ${status}    200
    ${status}=    Open Link Again    ${link}[0]
    Should Be Equal As Integers    ${status}    400    a used code signs nobody in
    ${code}    ${out}=    Web Login    aws    AKIDUNKNOWN
    Should Not Be Equal As Integers    ${code}    0
    Should Contain    ${out}    STS
    No Browser Errors Except Status Pages

Each CLI Web Login Opens Only Its Role View
    [Documentation]    bedrock-admin web login narrows to the setup in bedrock.yaml with no groups
    ...    (including when access comes from a group grant) and denies uncovered setups or missing
    ...    bedrock.yaml; bedrock-fleet web login serves global, group and account admins (with a
    ...    partial-coverage notice for setup-only account admins) and denies Bedrock users; bedrock
    ...    web login serves personal roles and denies admins; a legacy login without `view` keeps
    ...    full access.
    # 0. /login page explains each of the three commands clearly.
    Open App Page    aws    /login
    Page Should Contain    Bedrock users
    Page Should Contain    Your own usage and limit, with your personal Bedrock profile.
    Page Should Contain    Setup admins
    Page Should Contain    Your team's setup only: its users and spend.
    Page Should Contain    Fleet, group and account admins
    Page Should Contain    All the setups you oversee: a group's setups, a whole account, or the whole fleet.
    Take Screenshot    login-page

    # 1. bedrock-admin web login: group reader accessing a covered setup gets only that setup, no groups.
    ${dev_cfg}=    Write Setup Config    dev-setup    111122223333    dev
    ${apac_cfg}=    Write Setup Config    apac-setup    777788889999    apac
    Sign In With CLI    admin-dev    aws    AKIDGROUP    bedrock-admin    -f    ${dev_cfg}
    ${scope}=    Get Text    .acct .role
    Should Be Equal    ${scope}    Account admin: 111122223333/dev
    Go To    /setups
    @{setups}=    Table Column    Setup
    Length Should Be    ${setups}    1    only dev, not research
    Should Start With    ${setups}[0]    dev\n
    ${group_nav}=    Count Elements    aside nav a[href="/groups"]
    Should Be Equal As Integers    ${group_nav}    0
    ${status}=    Go To    /groups
    Should Be Equal As Integers    ${status}    403
    Go To    /profile
    ${profile}=    Get Text    main
    Should Contain    ${profile}    Session view:
    Should Contain    ${profile}    Setup dev
    # Apply-recorded setup admin opens its setup via bedrock-admin web login and is denied on bedrock-fleet.
    Sign In With CLI    apply-dev    aws    AKIDAPPLY    bedrock-admin    -f    ${dev_cfg}
    Go To    /setups
    @{apply_setups}=    Table Column    Setup
    Length Should Be    ${apply_setups}    1
    Should Start With    ${apply_setups}[0]    dev\n
    Go To    /profile
    ${apply_profile}=    Get Text    main
    Should Contain    ${apply_profile}    Setup admin (from apply)
    ${code}    ${out}=    Web Login    aws    AKIDAPPLY    cli=bedrock-fleet
    Should Not Be Equal As Integers    ${code}    0
    Should Contain    ${out}    bedrock-admin web login
    # Whole-account admin is denied on bedrock-admin web login with a hint to use bedrock-fleet web login.
    ${code}    ${out}=    Web Login    aws    AKIDACCOUNT    -f    ${apac_cfg}    cli=bedrock-admin
    Should Not Be Equal As Integers    ${code}    0
    Should Contain    ${out}    bedrock-fleet web login
    # Uncovered setup is denied without falling back to the group view.
    ${code}    ${out}=    Web Login    aws    AKIDGROUP    -f    ${apac_cfg}    cli=bedrock-admin
    Should Not Be Equal As Integers    ${code}    0
    Should Contain    ${out}    bedrock-fleet web login
    # Without bedrock.yaml, bedrock-admin web login exits with a clear message.
    ${code}    ${out}=    Web Login    aws    AKIDGROUP    cli=bedrock-admin
    Should Not Be Equal As Integers    ${code}    0
    Should Contain    ${out}    bedrock.yaml
    Should Contain    ${out}    bedrock-fleet web login

    # 2. bedrock-fleet web login: partial account admin sees the "N of M setups" notice; user is denied;
    # global admin /access shows Setup admins (from apply).
    Sign In With AWS    fleet-global    aws    AKIDGLOBAL    /access
    Page Should Contain    Setup admins (from apply)
    Page Should Contain    apply-dev-admin
    Sign In With AWS    fleet-partial    aws    AKIDSETUP    /setups
    Page Should Contain    You can see 1 of 2 setups in this account.
    ${code}    ${out}=    Web Login    aws    AKIDUSER    cli=bedrock-fleet
    Should Not Be Equal As Integers    ${code}    0
    Should Contain    ${out}    bedrock web login

    # 3. bedrock web login: admin roles are denied with a hint to use bedrock-fleet web login.
    FOR    ${key}    IN    AKIDGLOBAL    AKIDGROUP    AKIDACCOUNT
        ${code}    ${out}=    Web Login    aws    ${key}    cli=bedrock
        Should Not Be Equal As Integers    ${code}    0
        Should Contain    ${out}    bedrock-fleet web login
    END

    # 4. Legacy login without a `view` field keeps full role-based access.
    Legacy AWS Sign In    legacy-group    aws    AKIDGROUP
    ${scope}=    Get Text    .acct .role
    Should Be Equal    ${scope}    Group admin: platform-team
    ${status}=    Go To    /groups
    Should Be Equal As Integers    ${status}    200
    Legacy AWS Sign In    legacy-user    aws    AKIDUSER
    ${path}=    Current Path
    Should Be Equal    ${path}    /me
    No Browser Errors Except Status Pages

My Usage Shows Only The User's Own Spend
    [Documentation]    A Bedrock user (their personal bedrock-user role) sees their own spend, limit,
    ...    status and models, and nothing of other people, setups or totals.
    Sign In With AWS    user    aws    AKIDUSER
    ${path}=    Current Path
    Should Be Equal    ${path}    /me
    ${h1}=    Get Text    h1
    Should Be Equal    ${h1}    My usage
    ${chip}=    Get Text    .scope >> span[aria-hidden=true]
    Should Be Equal    ${chip}    Bedrock user · dev    the pill is the scope, not the page
    ${crumbs}=    Get Text    .crumbs
    Should Be Empty    ${crumbs}    the H1 names the page; no crumbs repeat it
    ${side}=    Get Texts    aside nav a
    Length Should Be    ${side}    1    only My usage; Your profile is in the account menu
    ${profile}=    Count Elements    a[href="/profile"]
    Should Be Equal As Integers    ${profile}    1    one Your profile, in the account menu
    Page Should Contain    dev-user02@example.com
    ${nav}=    Count Elements    aside nav a[href="/setups"], aside nav a[href="/users"], aside nav a[href="/groups"], aside nav a[href="/access"]
    Should Be Equal As Integers    ${nav}    0
    ${months}=    Count Elements    \#me-data-trend tbody tr
    Should Be True    6 <= ${months} <= 12
    ${models}=    Count Elements    \#me-models .hb
    Should Be True    ${models} > 0
    ${status}=    Get Text    \#me-status
    Should Be Equal    ${status}    active
    ${body}=    Get Text    main
    Should Not Contain    ${body}    dev-user01
    Should Not Contain    ${body}    research
    FOR    ${page}    IN    /setups    /users    /setups/111122223333/dev    /access
        Go To    ${page}
        ${path}=    Current Path
        Should Be Equal    ${path}    /me    admin pages send a user to My usage
    END
    FOR    ${page}    IN    /api/dashboard    /api/search    /users?format=csv
        ${status}=    Go To    ${page}
        Should Be Equal As Integers    ${status}    403
    END
    Take Screenshot    me
    No Browser Errors Except Status Pages

My Usage Draws The Dashboard's Charts
    [Documentation]    My usage has the admin dashboard's spend and trend charts, of the user's own
    ...    spend: this month against last with the user's limit as a line, and the months with the
    ...    current one marked as so far. Both toggle to their tables.
    Sign In With AWS    user-charts    aws    AKIDUSER
    ${drawn}=    Count Elements    .chart.drawn[data-chart=spend], .chart.drawn[data-chart=trend]
    Should Be Equal As Integers    ${drawn}    2
    ${hint}=    Get Text    \#me-data-spend .hint
    Should Contain    ${hint}    limit
    ${svg}=    Get Text    \#me-data-spend .plot
    Should Contain    ${svg}    limit $
    ${series}=    Count Elements    \#me-data-spend .fallback thead th.num:has-text("cumulative")
    Should Be Equal As Integers    ${series}    2    this month and last
    ${trend}=    Get Text    \#me-data-trend .hint
    Should Contain    ${trend}    so far
    Click    \#me-data-spend .seg[data-mode] button[data-v=daily]
    Click    \#me-data-trend .seg[data-view] button[data-v=table]
    ${first}=    Get Text    \#me-data-trend tbody tr >> nth=0
    Should Contain    ${first}    (so far)
    Take Screenshot    me-charts
    No Browser Errors Except Status Pages

My Usage Shows A Past Month
    [Documentation]    My usage has the admin pages' Month picker: a past month drives the cards, the
    ...    spend chart and the models, marks its trend row, and carries to the other pages; a trend
    ...    month links to itself, and Back to current month drops the month again.
    Sign In With AWS    user-month    aws    AKIDUSER
    @{months}=    Option Values    select[name="month"]
    Should Be True    len(${months}) >= 6    the user's months, newest first
    ${start}=    Run JavaScript    document.querySelector('select[name="month"]').value
    ${now}=    Get Text    \#me-kpis .kpi .val >> nth=0
    ${older}=    Set Variable    ${months}[2]
    Select And Wait For Navigation    select[name="month"]    ${older}
    ${path}=    Current Path
    Should Contain    ${path}    month=${older}
    ${cards}=    Get Text    \#me-kpis
    Should Contain    ${cards}    Days with usage
    Should Contain    ${cards}    Status now
    Should Not Contain    ${cards}    forecast
    ${then}=    Get Text    \#me-kpis .kpi .val >> nth=0
    Should Not Be Equal    ${then}    ${now}    the spend card follows the month
    ${models}=    Get Text    \#me-models h3
    Should Not Contain    ${models}    this month
    ${limit}=    Count Elements    \#me-data-spend .plot text:has-text("limit $")
    Should Be Equal As Integers    ${limit}    0    a past month has no limit line
    ${sel}=    Get Attribute    \#me-data-trend tbody tr.sel a    href
    Should End With    ${sel}    month=${older}
    ${profile}=    Get Attribute    .acct .menu a.item[href^="/profile"]    href
    Should Contain    ${profile}    month=${older}    the month carries to the other pages
    Click    \#me-data-trend .seg[data-view] button[data-v=table]
    Click And Wait For Navigation    \#me-data-trend tbody a[href$="month=${months}[1]"]
    ${shown}=    Run JavaScript    document.querySelector('select[name="month"]').value
    Should Be Equal    ${shown}    ${months}[1]    a trend month opens itself
    Click And Wait For Navigation    a.backcur
    ${path}=    Current Path
    Should Not Contain    ${path}    month=
    ${shown}=    Run JavaScript    document.querySelector('select[name="month"]').value
    Should Be Equal    ${shown}    ${start}    the month a fresh visit shows
    Take Screenshot    me-month
    No Browser Errors Except Status Pages

Month Picker Matches Across Pages And Falls Back On Empty Months
    [Documentation]    Every page with a Month picker offers the exact same list of months for the
    ...    signed-in scope (only months with data plus the current month), and a ?month= with no data
    ...    falls back to the newest available month with a notice.
    Sign In As    global    /
    @{dash_months}=    Option Values    select[name="month"]
    Should Not Be Empty    ${dash_months}
    FOR    ${page}    IN    /products    /regions    /models    /spend    /setups/111122223333/dev
        Go To    ${page}
        @{opts}=    Option Values    select[name="month"]
        Lists Should Be Equal    ${opts}    ${dash_months}    ${page}: month options match overview
    END
    # A valid month within retention that has no data falls back with a notice.
    ${empty_month}=    Evaluate    (lambda d: f"{d.year - 1}-{d.month:02d}")(datetime.datetime.now(datetime.timezone.utc))    modules=datetime
    FOR    ${page}    IN    /    /products    /setups/111122223333/dev
        Go To    ${page}?month=${empty_month}
        ${note}=    Get Text    .notice.info
        Should Contain    ${note}    No data for
        @{opts}=    Option Values    select[name="month"]
        Should Not Contain    ${opts}    ${empty_month}
    END
    No Browser Errors

Your Profile Explains The AWS Identity And Its Access
    [Documentation]    Your profile shows the identity STS confirmed (the SSO permission set, role,
    ...    session and ARN) and each mapping it matched, and never a credential.
    Sign In With AWS    profile    aws    AKIDGLOBAL
    Click    .acct summary
    Click And Wait For Navigation    .menu a[href="/profile"]
    ${h1}=    Get Text    h1
    Should Be Equal    ${h1}    Your profile
    ${set}=    Get Text    \#pf-permset
    Should Start With    ${set}    FleetAdmin
    ${arn}=    Get Text    \#pf-arn
    Should Be Equal    ${arn}    arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c/achen@example.com
    ${session}=    Get Text    \#pf-session
    Should Be Equal    ${session}    achen@example.com
    ${access}=    Get Text    \#pf-access tbody
    Should Contain    ${access}    Global admin
    Should Contain    ${access}    global admin roles
    ${body}=    Get Text    main
    Should Not Contain    ${body}    AKIDGLOBAL
    Should Not Match Regexp    ${body}    (AKIA|ASIA)[A-Z0-9]{12}
    Sign In With AWS    profile-user    aws    AKIDUSER
    Go To    /profile
    ${access}=    Get Text    \#pf-access tbody
    Should Contain    ${access}    Bedrock user
    Should Contain    ${access}    bedrock-user-dev-*
    Take Screenshot    profile
    No Browser Errors Except Status Pages

Sign Out Ends The Session
    [Documentation]    Sign out (a CSRF-checked POST) drops the session cookie. With the dev sign-in,
    ...    the next page signs in again at once; with the AWS sign-in it would need web login.
    Sign In As    global
    @{cookies}=    Cookie Names
    Should Not Be Empty    ${cookies}
    Click    .acct summary
    Click And Wait For Navigation    form[action="/logout"] button
    ${path}=    Current Path
    Should Start With    ${path}    /signed-out
    ${h1}=    Get Text    h1
    Should Be Equal    ${h1}    Signed out
    @{after}=    Cookie Names
    FOR    ${c}    IN    @{cookies}
        Should Not Contain    ${after}    ${c}
    END

A Sign Out From An Older Session Asks Again
    [Documentation]    A tab opened before signing in again posts the older session's token: the
    ...    app asks once more with the current token instead of an error, and signs out nobody until
    ...    then. The standalone page keeps its gap between the brand and the card with the sidebar
    ...    collapsed to a rail.
    Sign In As    global
    Click    .rail-toggle
    Run JavaScript    document.querySelector('form[action="/logout"] input[name=csrf]').value = 'from-an-older-session'
    Click    .acct summary
    Click And Wait For Navigation    form[action="/logout"] button
    ${path}=    Current Path
    Should Be Equal    ${path}    /logout
    ${h1}=    Get Text    h1
    Should Be Equal    ${h1}    Sign out?
    ${gap}=    Run JavaScript    document.querySelector('.card').getBoundingClientRect().top - document.querySelector('.plain .logo').getBoundingClientRect().bottom
    Should Be True    ${gap} >= 16    the brand sits ${gap}px above the card
    Click And Wait For Navigation    .card button[type=submit]
    ${path}=    Current Path
    Should Start With    ${path}    /signed-out
    Run JavaScript    localStorage.removeItem('sidebar')

Setup ID Separators Canonicalize And Show Display Spelling
    [Documentation]    A ?id= query with - or _ separators canonicalizes to match the setup and
    ...    renders its display_id spelling across the overview and setups table.
    Set Setup Display ID    research    re-search
    Start Web App    sepcheck    global
    Sign In As    sepcheck
    Go To    /?id=re-search
    Page Should Contain    re-search
    Go To    /setups?id=re_search
    @{ids}=    Table Column    Setup
    Length Should Be    ${ids}    1
    Should Contain    ${ids}[0]    re-search
    No Browser Errors
    [Teardown]    Run Keywords    Stop Web App    sepcheck    AND    Set Setup Display ID    research    ${EMPTY}



*** Keywords ***
Start The Fleet
    ${n}=    Start Fake Fleet
    Log    seeded ${n} objects
    Start Web App    global
    Start Web App    group
    Start Web App    account
    Start Web App    setup
    Start Web App With AWS Sign In    aws

Signing In With AWS Shows
    [Arguments]    ${key}    ${role}    ${home}
    ${out}    ${status}=    Sign In With AWS    ${key}    aws    ${key}
    ${path}=    Current Path
    Should Be Equal    ${path}    ${home}
    IF    "${role}" == "No access"
        Should Be Equal As Integers    ${status}    403
        Page Should Contain    arn:aws:iam::111122223333:role/ReadOnly
    ELSE IF    "${role}" == "My usage"
        Should Be Equal As Integers    ${status}    200
        ${h1}=    Get Text    h1
        Should Be Equal    ${h1}    ${role}
    ELSE
        Should Be Equal As Integers    ${status}    200
        ${got}=    Get Text    .acct .role
        Should Be Equal    ${got}    ${role}
    END
    No Browser Errors Except Status Pages

No Browser Errors Except Status Pages
    [Documentation]    The 400, 403 and 404 pages log the failed load as a console error; nothing else may.
    ${errors}=    Pop Browser Errors
    FOR    ${e}    IN    @{errors}
        Should Match Regexp    ${e}    status of 40[034]
    END
