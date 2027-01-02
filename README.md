# The league's server

This is the server behind [openbotpokerleague.org](https://openbotpokerleague.org):
the website, sign-in, the coaches' accounts, the bots they publish and the
Leaderboards.

We're sharing this mostly to help coaches and players understand the league
they're playing in. There should be no need to actually build and run this code
yourself, but you're welcome to.

To build a bot or play in the league, start with
[`botpoker`](https://github.com/open-bot-poker-league/botpoker).

## Build and test it

The server shares code with `botpoker`, so it needs a copy of that repo beside
it, in a folder called `botpoker`. This version goes with the commit below. You
also need Go and a C compiler: see the
[Install Guide](https://openbotpokerleague.org/docs/install.md).

```sh
git clone https://github.com/open-bot-poker-league/botpoker
git clone https://github.com/open-bot-poker-league/server
git -C botpoker checkout 56211e047f1b14a6a71cab553087a37cb03f70a2
cd server
go build ./...
go test ./...
```

Some tests are skipped unless you ask for them. To see which and why, run
`go test -v ./...`.

## Run it

```sh
go run ./obpl-server --dir ../league --site ../botpoker
```

Your own copy of the website is now at <http://localhost:8790>. The server keeps
all its data in the folder `league`. Nobody can sign in until you give it a
GitHub or Google app of your own. `go doc ./obpl-server` lists the settings.

`obpl-server/Dockerfile` builds the image for our own site. It needs our
own source folder, so it doesn't build from the public repos as they are.

## Report a security problem

Please [report it privately](https://github.com/open-bot-poker-league/server/security/advisories/new), not in a public issue. Say how to
reproduce it, if you can.

## License

The server is under the [GNU AGPL, version 3](LICENSE), with three
[additional terms](ADDITIONAL-TERMS.md). They require you to keep our credit line and
to mark your version as changed, and they give no rights to our name or logo. Other
people's work in it is listed in [THIRD-PARTY.md](THIRD-PARTY.md).
