# Third-Party Components

The Windows release includes a Python 3.11 runtime and third-party packages in
`runtime/Lib/site-packages/`. Their package metadata and license files are
shipped alongside each package, including the `wechatauto-replica` metadata.
Python's license is in `runtime/LICENSE.txt`.

The Go application dependencies and their notices are listed in `licenses/`.
The application uses the database-reading portion of `wechatauto-replica`;
other capabilities in that third-party package are not called by this app.
The bundled reader includes a narrowly scoped Windows drive-root path fix
based on upstream commit 7a07df6 (wechatauto-replica issue #32). Its original
package version metadata remains unchanged; see the V4.0.1 implementation
record for the regression test and provenance.

The complete application bundle is provided for local, user-authorized
analysis. See each bundled component's license for its terms.
