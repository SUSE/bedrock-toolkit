# Robot Framework variable file for the bedrock-admin e2e tests.
# Copy it to config/<you>.py (ignored by git); run.sh passes config/$USER.py, or E2E_CONFIG=<file>.
# The cli suite needs no variable file. Every value is optional unless marked required.

# Admin: a profile in ~/.aws/config with admin rights in the test account (required for every suite but cli).
# Sign in before the run, for example: bedrock-admin login --profile <ADMIN_PROFILE>
ADMIN_PROFILE = "default"

# Bedrock region of the test setups. The web-search suite needs us-east-1, eu-west-1 or ap-northeast-1.
REGION = "us-west-2"

# models: in the test config: the models the test users may call (plus the baseline models in
# models.toml, which bedrock-admin always adds), which apply enables and the suites call. Empty: the
# Opus, Sonnet and Haiku 5.5 inference profiles for REGION (us., eu. or global. prefix). user-access
# checks that a baseline model MODELS doesn't list works and an unlisted model (Claude Haiku 4.5) is denied.
MODELS = []

# product tag of the test users.
PRODUCT = "bedrock-e2e"

# bedrock-admin block: the admin permission set (exempt from the deny), and a test permission set
# an org admin has given the deny with bedrock-admin block apply --method permission-set (the
# account suite then expects block status to show it; empty: not checked).
ADMIN_PERMISSION_SET = "BedrockAdmin"
BLOCK_TEST_PERMISSION_SET = ""

# Every AWS suite applies its own setup, id e2e<run id> (usage: id usage), next to any other setup
# in the account, and uninstalls it (with its bucket) at the end. True: keep it for a look; remove
# it later with bedrock-admin uninstall --id <id> --yes --delete-data after removing its users.
KEEP_SETUP = False

# A second region for the account suite's cross-region shared cost export test: a setup there reads
# the cost export of a setup in REGION. Empty: that test is skipped.
OTHER_REGION = ""

# A region for the account suite's data retention test, which changes the account-wide Bedrock data
# retention mode there (to default, then none) and puts the old mode back at the end. Other setups
# use data_retention: {mode: unmanaged}. Empty: that test is skipped.
DATA_RETENTION_REGION = ""

# SSO: the runner's own IAM Identity Center profile in the test account, used by user-access (it
# onboards the runner as a user of the run's setup). Sign in before the run:
# bedrock login --profile <SSO_PROFILE>
SSO_PROFILE = ""

# billing: a profile that is not an SSO login (for example an IAM user's access key), for the
# untracked-spend check. Empty: ADMIN_PROFILE.
UNTRACKED_PROFILE = ""

# Emails of the test users, <run id>-<x>@<TEST_EMAIL_DOMAIN>. Budget emails to them bounce;
# set NOTIFY_EMAIL to receive them (the billing "manual" test asks whether one arrived).
TEST_EMAIL_DOMAIN = "example.com"
NOTIFY_EMAIL = ""

# Pick a run id instead of a random one (billing phases 2 and 3 pick the newest unfinished run).
RUN_ID = ""

# False: skip tests that ask a question (for unattended runs).
INTERACTIVE = True
