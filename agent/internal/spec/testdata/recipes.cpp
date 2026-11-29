#include "io.hpp"
#include <set>
#include <vector>
#include <utility>
#include <algorithm>

// The recipes quoted in the writer's system prompt: a permutation and a
// connected simple graph built constructively in generation mode, read with
// the ordinary calls in validation mode, checked with ensure in both.
void spec(IO& io) {
    int n = io.size(2, 6, "n");
    int m = io.size(n - 1, n * (n - 1) / 2, "m");
    io.eoln();
    std::vector<long long> p;
    if (io.is_gen()) {
        for (int i = 1; i <= n; i++) p.push_back(i);
        for (int i = n - 1; i > 0; i--) std::swap(p[i], p[io.random(0, i)]);
        for (auto v : p) io.write_integer(v);
    } else {
        p = io.array(n, 1, n, "p");
    }
    io.ensure(std::set<long long>(p.begin(), p.end()).size() == p.size(), "p has distinct values");
    io.eoln();
    std::vector<std::pair<int,int>> e;
    if (io.is_gen()) {
        std::set<std::pair<int,int>> used;
        for (int v = 2; v <= n; v++) { int u = io.random(1, v - 1); used.insert({u, v}); }
        while ((int)used.size() < m) {
            int u = io.random(1, n), v = io.random(1, n);
            if (u != v) used.insert({std::min(u, v), std::max(u, v)});
        }
        e.assign(used.begin(), used.end());
        for (int i = (int)e.size() - 1; i > 0; i--) std::swap(e[i], e[io.random(0, i)]);
        for (auto [u, v] : e) { io.write_integer(u); io.write_integer(v); io.eoln(); }
    } else {
        for (int i = 0; i < m; i++) { int u = io.integer(1, n, "u"), v = io.integer(1, n, "v"); io.eoln(); e.push_back({u, v}); }
    }
    std::set<std::pair<int,int>> seen;
    std::vector<int> dsu(n + 1);
    for (int i = 0; i <= n; i++) dsu[i] = i;
    auto find = [&](int x) { while (dsu[x] != x) x = dsu[x] = dsu[dsu[x]]; return x; };
    for (auto [u, v] : e) {
        io.ensure(u != v, "no self-loops");
        io.ensure(seen.insert({std::min(u, v), std::max(u, v)}).second, "no duplicate edges");
        dsu[find(u)] = find(v);
    }
    for (int v = 1; v <= n; v++) io.ensure(find(v) == find(1), "graph is connected");
    io.eof();
}
