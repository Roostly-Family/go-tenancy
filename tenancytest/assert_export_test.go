package tenancytest

// IsolationProblems is the core of AssertIsolated, opened to the package's
// external tests: they assert a failure through its error, where
// AssertIsolated would fail a testing.TB.
var IsolationProblems = isolationProblems
