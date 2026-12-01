# Account-scoped Live TV
Assign households under **Admin > Live TV > Allowed Accounts** for each provider.
An explicit empty selection grants access to nobody. Existing configurations with
no account field keep their legacy visibility until **Require Account Assignment**
is enabled. Enable that setting after assigning providers to households so new
accounts cannot inherit unassigned providers. The older single-provider connection
has a separate Legacy Provider Accounts selection.

Account assignments and existing Allowed Profiles restrictions are intersected.
The primary (master) account's own profiles are filtered like any other household,
so assign providers to it as well before enabling **Require Account Assignment**.
Once account rules are used, profiles keep their favorites, hidden channels,
categories, filtering, tuning and guide offset, but provider connections are
managed by the administrator: a profile's own provider copy is ignored, hidden from
sub-accounts and kept unchanged when they save their settings. Guide queries only
return visible channels for the selected profile; recording requests use the
server's authorized channel URL instead of a submitted arbitrary URL. Catch-up
playback accepts the archive URLs the server issued to that profile. Administrator
configuration remains available through the management interface.
