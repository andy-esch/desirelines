# Alert: New login created, or sign-in attempts refused repeatedly

**Symptom**: someone created a login, or Google refused 10 or more sign-in
attempts in 10 minutes. A login alone reaches no data: the API and Firestore
require [admission](../architecture/authentication.md#session-admission).

The log entries hold email and IP addresses. Keep them out of chat and tickets.

## First place to look

Read the log in the environment that alerted:

```bash
gcloud logging read 'logName="projects/<project>/logs/identitytoolkit.googleapis.com%2Frequests"' \
  --project=<project> --freshness=1h \
  --format='table(timestamp,severity,jsonPayload.methodName,jsonPayload.status.message,jsonPayload.response.isNewUser)'
```

**"Returned to normal" doesn't mean it's fixed.** The alert closes by itself a few minutes
later, but the login is still there.

Another login created while the alert is open sends no new notification, so
look for more than one.

## A new login

1. **Did you just let someone in?** If so, there's nothing to do.
2. Find the entry with `isNewUser` true, and its `jsonPayload.response.localId`. Look that
   user ID up in the Firebase console under Authentication.
3. Check whether it got access: look for `allowlist/<uid>` in Firestore. If that
   exists and you didn't invite the person, treat it as an incident. Delete that
   document first, which ends their access.
4. If you don't know the person, disable the login in the Firebase console. Delete it
   once you're sure it isn't anyone's. If you can't tell, leave it disabled.
5. Find out how it got in. New sign-ups should be closed unless
   `allow_new_sign_ups` is on. If they are open, set `allow_new_sign_ups` to
   `false` and deploy. To close them right away, turn off "Enable create (sign-up)" in the
   Identity Platform settings.

## Many refused attempts

The attempts were blocked. `jsonPayload.status.message` says why:

| Message | Meaning |
|---|---|
| `ADMIN_ONLY_OPERATION` | New sign-ups are closed |
| `MISSING_RECAPTCHA_TOKEN` and other reCAPTCHA errors | The [bot check](../guides/operations.md#change-the-email-bot-check) refused it |
| `INVALID_OOB_CODE`, `EXPIRED_OOB_CODE` | A used, old or made-up link |

- **Different addresses, or one caller:** probably a bot. Nothing is needed unless it
  goes on for hours or a login was created.
- **One address you know:** a real person can't get in. If the bot check is refusing them, set it to
  `AUDIT`. If they're new and invited, turn on `allow_new_sign_ups`.
