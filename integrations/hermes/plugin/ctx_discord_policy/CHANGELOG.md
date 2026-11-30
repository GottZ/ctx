# Changelog — ctx_discord_policy

Changes of the plugin from 3.0.3 on. Earlier versions are described in the commit history of this directory.

## 3.0.3

- **Allowlist changes stay in force.** The admission wrap (A5) puts a copy of the adapter's user allowlist
  plus the member on the adapter for one call of Hermes' message admission and then puts Hermes' list back.
  Two changes Hermes made to its list during that call were lost: since Hermes 0.23.2 the adapter re-reads
  `DISCORD_ALLOWED_USERS` (`discord.allow_from`) there when `config.yaml` changed and assigns a new list, and
  a pairing revoke from another thread removes the user from whatever list the adapter holds. The adapter
  then kept the old list until it connected again, or until a later edit was first read outside such a call:
  a removed user's messages were still admitted (with `DISCORD_ALLOWED_ROLES` set, the runner then
  authorized them too) and an added user's were not. Now a list Hermes assigned during the call stays, and a
  removal Hermes makes from the wrap's copy is made to Hermes' list as well (additions never are).
- **`hermes plugins validate` passes.** When Hermes did not confirm a hook registration with a handle (only
  after it gave up on a load that ran too long, and always in the validator's capability probe), `register()`
  raised. It now leaves the profile unarmed and returns, as it does under `plugins.isolation: host`: members of
  servers routed to that profile still get no turn.
- **The README discloses more**: how the plugin changes Hermes at runtime and for how long, which paths it
  leaves to Hermes, what members' turns cost and which memory they see, how members' text reaches your own
  turns, who answers approval cards by default and the setting that keeps them with the operators, and the
  credential calls. It no longer says "one session per member": members' messages in a conversation channel
  that do not address the bot share one session.
