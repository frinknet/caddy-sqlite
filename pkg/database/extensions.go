package database

// The driver is modernc.org/sqlite, a transpiled SQLite with no cgo. Its
// compile-time options already enable FTS5, JSON1, math functions, soundex,
// rtree, geopoly, dbpage, dbstat, session and RBU, so those need no wiring
// here: they are available on every connection OpenDB returns.
//
// sqlite-vec is not part of the SQLite amalgamation. Importing the driver's vec
// package installs it with sqlite3_auto_extension, so every connection opened
// afterwards has the vec0 virtual table and the vec_* functions. It is imported
// here rather than from the root package so the unit tests of this package,
// which is the only place that opens a database, link it too.
//
// Loadable extensions are not an option: the driver is pure Go, so there is no
// dlopen and no load_extension path. An extension has to be compiled in, either
// as a driver option like the ones above or as a Go package like vec.
import _ "modernc.org/sqlite/vec"
