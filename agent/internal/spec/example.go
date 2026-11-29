package spec

import _ "embed"

// GoodSpec is a complete bidirectional fixture for five positive integers up
// to 10^6 on one line. Other packages use it in fuzz/pipeline integration tests.
//
//go:embed testdata/five.cpp
var GoodSpec string

//go:embed testdata/ensure.cpp
var ensureSpec string

//go:embed testdata/tree.cpp
var treeSpec string

//go:embed testdata/token.cpp
var tokenSpec string

//go:embed testdata/impossible.cpp
var ImpossibleSpec string

//go:embed testdata/drift.cpp
var DriftSpec string

//go:embed testdata/plus.cpp
var plusSpec string

//go:embed testdata/wide.cpp
var wideSpec string

//go:embed testdata/random_size.cpp
var randomSizeSpec string

// recipesSpec is the constructive permutation and connected-graph code quoted
// in the writer's system prompt, kept compiling and round-tripping by test.
//
//go:embed testdata/recipes.cpp
var recipesSpec string

// sumCasesSpec is the shared-total recipe quoted in the writer's prompt.
//
//go:embed testdata/sumcases.cpp
var sumCasesSpec string

// badSumSpec applies the shared total only when generating: the shape the
// floor's same-bounds check exists to reject.
//
//go:embed testdata/badsum.cpp
var badSumSpec string
