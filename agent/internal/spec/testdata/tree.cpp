#include "io.hpp"

void spec(IO& io) {
    int n = io.size(1, 8, "n");
    io.eoln();
    auto edges = io.tree(n);
    io.ensure(edges.size() == static_cast<std::size_t>(n - 1), "a tree has n-1 edges");
    io.eof();
}
