# wakapi – AI agent instructions
Read `README.md` for general information about the project.

## Coding guidelines
Here's an unordered, non-comprehensive collection of conventions for this project.

- Whenever in doubt, check back with the prompting user instead of blindly making assumptions.
- Minimalism is key: we'd like to keep code complexity preferably small, only pull in external dependencies when really needed, etc. Don't overengineer things.
- Even for tests, we don't aim for crazy high test coverage. Instead, make the tests rather just cover the bare minimum, that is, the "core" of the functionality under test.
- Core "layers" of this project are `models/`, `repositories/`, `services/` and `views/`.
- Repositories shall remain rather generic, i.e. not too implementation-specific and bespoke methods in there. Example: the notion of an "AI heartbeat" may only live on the service layer or above.
- Regarding file structure, put type definitions / structs as well as constants and "global" variables on top, followed by struct methods / receiver methods, and "standalone", static, utility methods at the bottom. Also, public / exported methods before private ones.
- No line length limit: don't wrap code or comment by a fixed length. Instead, put line breaks or empty lines only where they actually add to better understanding / clarity.
- In general, code should be structured preferably simple, well readable and easy to understand.
- When in doubt, prefer an "object-oriented" programming style (knowingly that's not necessarily idiomatic Go always) over an "procedural" style.
- Be minimalist with comments and only put them where needed for understanding.
- Never commit or push yourself unless explicitly asked to.
- Don't ever run any database queries on your own, unless explicitly asked to.
- Don't install or update dependencies yourself, but ask the prompting user to.
- Don't run any Docker containers or third-party services yourself without asking for permission.
- When GoLand MCP is available, prefer using it's tools over plain (`grep`, `sed`, etc.) commands where sensible.

## Code gotchas
- When inserting entities, GORM will also [upsert associated entities](https://gorm.io/docs/create.html#Create-With-Associations) by default, e.g. recreate / "resurrect" a user that had just been deleted (happened in [#1034](https://github.com/muety/wakapi/issues/1034)). Usually, we wouldn't want this, which is why we started to set `Omit(clause.Associations)` in some repo methods where there's a risk (e.g. non-nil `User` property). This should be kept in mind whenever working on `Create()` / `Update()` queries in repos. Also, when omitting association upserts, GORM won't automatically stamp the foreign key column from the associated object (e.g. won't set `user_id = user.ID`), so make sure its set explicitly. 