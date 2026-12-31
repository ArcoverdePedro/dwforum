# Tor: how the forum is published

The `tor` container only publishes the onion service; the `forum` container has
no network at all (`network_mode: none`). The two talk through a Unix socket in
the `forum-sock` volume, so not even a bug in the app can reveal the server's IP.

```
Tor Browser ── 3 relays ── rendezvous point ── 3 relays ── tor ──(Unix socket)── forum
```

## The configuration (`tor/torrc`)

| Line | What it is for |
|---|---|
| `SocksPort 0` | This Tor does not browse; it only publishes the service. |
| `HiddenServiceDir /var/lib/tor/forum` | Holds the private key of the `.onion` address (`tor-data` volume: **back it up**). |
| `HiddenServicePort 80 unix:/run/forum/forum.sock` | Port 80 of the `.onion` goes to the forum's socket. |
| `HiddenServiceExportCircuitID haproxy` | Before each connection, Tor sends a `PROXY` line with the circuit ID. The forum uses that ID in place of the IP (which does not exist behind Tor) to limit logins, sign-ups, searches and pages per visitor: the proof of work below is paid once per circuit, not per page. The forum reads this line only on the Unix socket. |
| `HiddenServiceNumIntroductionPoints 5` | Introduction points are the relays a visitor reaches first. 5 instead of 3 keeps the site reachable when some are slow or under attack. It barely changes latency. |
| `MetricsPort 127.0.0.1:9035` | Numbers about this Tor, only inside the container. `deploy/update.sh` waits for them to know that the `.onion` is reachable, and fails if that does not happen within 5 minutes. |
| `HiddenServiceEnableIntroDoSDefense 1` | The introduction points limit the rate of introduction requests. |
| `HiddenServicePoWDefensesEnabled 1` | Proof of work (below). |
| `HiddenServiceMaxStreams 16` + `...CloseCircuit 1` | At most 16 open connections per circuit; a circuit that goes past that is closed. The forum keeps idle connections for 120 s (opening another costs a round trip over Tor), and this stops a single circuit from taking many of the 1024 slots: it takes 64 circuits, each paying the proof of work, to fill them. Tor Browser opens at most 6 per site. |

## Proof-of-work (PoW) defense

Under attack (many introduction requests), the service starts to require each
client to solve a small puzzle before being served, and serves first those who
did the most work. Normal visitors hardly notice (Tor Browser solves it by
itself); an attacker has to spend CPU on every connection. Without an attack,
nothing changes.

It requires **Tor 0.4.8 or newer** on both sides (Tor Browser 13 or newer
already has it). The image uses Alpine's Tor and is rebuilt every week. To check
the version in use:

```sh
sudo docker compose exec tor tor --version
```

With an old version, the option is ignored with a warning in the log
(`sudo docker compose logs tor`).

## Latency: where it comes from

Measured with `scripts/bench_onion.sh` (client and service on the same machine,
but over the normal path of 3 + 3 hops): each round trip through the circuit
costs ~0.85 s; a new connection costs two (opening the stream and the request),
~1.7 s. The server answers in under 1 ms. That is why the forum saves round
trips and bytes:

- **CSS inside the page:** a separate file cost +1 s on the first visit, and
  Tor Browser forgets its cache with every new identity.
- **Connections kept for 120 s:** someone who reads a page and clicks again does
  not pay for opening the stream (~0.85 s) a second time.
- **"Back" without the network:** pages stay in the browser's memory
  (`Cache-Control: private, no-cache`), and reloading a page that has not
  changed comes back as an empty `304` (ETag).
- **gzip on the HTML:** a page of 50 posts shrinks 3-4x from 50-80 KB.
  The CSRF token is masked differently in each response, so compression does
  not reveal it (BREACH attack).

To measure on your server: `./scripts/bench_onion.sh http://YOUR-ADDRESS.onion`
(needs `tor` running locally and `curl`).

## Scaling in the future: Onionbalance

[Onionbalance](https://onionbalance.readthedocs.io/) publishes a single `.onion`
address whose introduction points lead to several instances of the service, each
with its own Tor; the traffic is split among them.

It is not needed today: one instance of the forum serves far more than an onion
service can deliver, and the bottleneck is the Tor network, not the app. It is
not trivial here either: the forum keeps everything in a local SQLite file, so
several instances would need a shared database (or read-only replicas). If it is
ever needed, the first step is to run several `tor` containers (each with its own
`HiddenServiceDir`) in front of the same forum, with Onionbalance in front of
them: that splits the Tor load, which is the expensive part, without touching
the database. Two things would have to be solved first:

- **Proof of work.** Onionbalance does not publish the proof-of-work parameters
  in the main address's descriptor, so that address would lose the defense
  above. So says [Tor's documentation](https://onionservices.torproject.org/technology/security/pow/)
  as of May 2026: check the current state before using it.
- **Circuit IDs.** They are a counter of each Tor process. Two Tors on the same
  socket would repeat them, and different visitors would share the same limits
  on logins, sign-ups and searches. Each Tor needs a socket of its own, and the
  forum has to add which socket a connection came in on to the limits' keys.

## Single Onion Service: the shortcut that is **not** enabled

```
HiddenServiceNonAnonymousMode 1
HiddenServiceSingleHopMode 1
```

With this the server talks directly to the introduction and rendezvous points,
without the 3 relays on the service's side. The path has about half the hops, and
each round trip gets much faster.

The cost: **the service is no longer anonymous.** The relays it talks to directly
see the server's IP, and anyone who runs relays can find out where the forum is
hosted. It makes sense for someone who is already public (a newspaper that also
offers a `.onion`), not for a forum whose whole point is not to reveal the
server. The decision belongs to the forum's owner; it is off by default and this
repository does not enable it.
