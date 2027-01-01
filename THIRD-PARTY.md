# Third-party software

The Open Bot Poker League server uses code and artwork made by others. What it
is, and what each license requires, is listed here. `botpoker`, which the server
is built with, has
[its own list](https://github.com/open-bot-poker-league/botpoker/blob/main/THIRD-PARTY.md).

## In the server program

This repo holds none of this code: Go's own parts come with Go, and Go fetches
the rest when you build the server. A built server contains it, so if you
pass one on, include the notices linked here.

| Part | Version | License | Notices |
|---|---|---|---|
| Go's runtime and standard library, with the `golang.org/x` packages inside it | 1.27.5 | BSD-3-Clause | [license](third-party/go-LICENSE.txt), [patent grant](third-party/go-PATENTS.txt) |
| `go.yaml.in/yaml/v3` | v3.0.6 | MIT and Apache-2.0 | [license](third-party/yaml-LICENSE.txt), [NOTICE](third-party/yaml-NOTICE.txt), [Apache License](third-party/Apache-2.0.txt) |

**What they ask:** MIT and BSD ask you to keep the copyright notice and license
text, in the source and with a binary. BSD-3-Clause also says not to use the
authors' names to promote your product. Apache-2.0 asks for the license text, any
NOTICE file, and a note in files you changed.

## Art and fonts

- **Fonts:** any fonts the website uses belong to their respective owners and
  come under their own licenses. Our licenses don't cover them.
- **Icons:** the website's small drawings were made for it, except
  GitHub's and Google's logos below. They're under the server's license, like the
  pages they're in.
- **Logo:** made for the league. It's reserved: see
  [Name and logo](https://github.com/open-bot-poker-league/botpoker/blob/main/TRADEMARKS.md).
- **GitHub's mark:** on the home page and on the button that signs you in with
  GitHub. Both drawings are from GitHub's Octicons
  ([MIT](third-party/octicons-LICENSE.txt)). The mark is GitHub's trademark, and
  our licenses don't cover it.
- **Google's G:** used only on the button that signs you in with Google. It's
  Google's trademark, and our licenses don't cover it.
