# Alert: Sign-in email not sent

**Symptom**: someone who has access, or an open invitation, asked for a
[sign-in link](../architecture/authentication.md#sign-in-email) and the gateway couldn't send
it. They were told to try again, unless the daily limit was reached. Other addresses don't raise this alert, unless the
check itself is failing.

**To let someone in now**, [make a link by hand](../guides/operations.md#make-a-sign-in-link-by-hand).

## First place to look

```bash
gcloud logging read 'resource.labels.service_name="desirelines-api-gateway" jsonPayload.sign_in_email="failed"' \
  --project=<project> --freshness=1d --format='table(timestamp,jsonPayload.stage,jsonPayload.error)'
```

| Stage | Error | Fix |
|---|---|---|
| `check` | `daily limit for all addresses` | More email than expected. Check the `sent` entries below. It clears at midnight UTC |
| `check` | `decode sign-in email counts` | Delete the Firestore document `sign_in_emails/today`. This resets today's limits |
| `check` | Anything else | Firestore can't be read, or the person's invitation record is damaged |
| `link` | `ADMIN_ONLY_OPERATION` | The person is invited but has no login, and [new sign-ups](../architecture/authentication.md#new-sign-ups) are closed. Open them until they're in |
| `link` | `INSUFFICIENT_PERMISSION` or status 403 | The gateway lost its `signInLinkSender` role. Check the [custom roles](../guides/bootstrap.md#custom-roles) |
| `link` | `UNAUTHORIZED_DOMAIN` | Add the app's host to Firebase's authorized domains |
| `send` | `sign in: status 535` | The provider refused the key. [Replace it](../guides/secrets.md#mail-provider-key) |
| `send` | Another status, `unreadable reply` or a timeout | Check the provider's status page, the domain and its sending limits |

## Nothing failed, but the email didn't arrive

No alert covers this. Look at the time they asked:

```bash
gcloud logging read 'resource.labels.service_name="desirelines-api-gateway" jsonPayload.sign_in_email=("sent" OR "declined")' \
  --project=<project> --freshness=1d --format='table(timestamp,jsonPayload.sign_in_email,jsonPayload.reason)'
```

- **`sent`:** the provider accepted it. Look at the provider's log, then in the spam folder.
- **`declined`, `address has no access`:** check for a typo, or a closed or missing invitation.
- **`declined`, `login is disabled`:** someone disabled it in the Firebase console.
- **`declined`, `a link was just sent`:** the earlier link still works.
- **`declined`, `daily limit for this address`:** someone keeps asking for it, and it may not be them.
  Make a link by hand.
