# Native Marketplace listing refresh

Target: mautrix-meta revision 180b9ce42804152fe584872a4c3351ddf6bb4919 (the Nox production bridge revision).

The connector extension obtains the seller listing collection using the existing logged-in Meta client in the bridge process. No separate browser or session is required. It parses structured seller-owned listing data, verifies price and availability fields, and atomically writes a private JSON snapshot. It fails closed on invalid, incomplete or ambiguous data.

Build: apply connector.patch to the target revision, copy the two Go files to pkg/connector, then run go test -tags goolm ./pkg/connector -run TestMarketplace and go build -tags goolm ./cmd/mautrix-meta.

The snapshot loop is opt-in through CHATTERBOX_MARKETPLACE_SNAPSHOT and CHATTERBOX_MARKETPLACE_MXID. Use a private directory writable by the bridge and readable by Chatterbox. Chatterbox must consume this snapshot rather than the retired browser refresh.

## Production deployment on Nox

The native bridge binary is installed at `/usr/local/bin/mautrix-facebook-listings`. The original bridge binary remains unchanged at `/usr/local/bin/mautrix-facebook-repair`.

The systemd override `/etc/systemd/system/mautrix-meta.service.d/zz-chatterbox-listings.conf` selects the native binary and configures the refresh output at `/var/lib/chatterbox-listings/listings.json`. The directory is owned by the bridge service account with the Chatterbox service user's group, mode 2750; snapshots use mode 0640. The configured Matrix seller ID selects exactly one existing bridge login. All refreshes occur within the bridge process, starting after 10 seconds and repeating every 10 minutes (one minute on failure).

To roll back the bridge, remove only the Chatterbox-specific override, reload systemd and restart mautrix-meta.service. Chatterbox will suppress replies if its snapshot expires. Deploy the Chatterbox handler using the normal deploy-marketplace-replies.sh script after the native snapshot is readable.

Verified 2026-12-03: four bridge parser tests and 35 Chatterbox tests passed; Nox retrieved five live listings (three available, two sold). Both production services were active, and both previously sent manual replies returned already_sent with the new listing source. No browser timer remains enabled.
