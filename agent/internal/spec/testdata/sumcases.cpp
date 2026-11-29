#include "io.hpp"
#include <algorithm>

// The "sizes that share a total" recipe quoted in the writer's system prompt:
// t cases, 2 <= n <= 200000, sum of n <= 200000, bounded case by case.
void spec(IO& io) {
    int t = io.size(1, 10000, "t"); io.eoln();
    long long left = 200000;
    for (int i = 0; i < t; i++) {
        long long reserve = 2LL * (t - i - 1);
        int n = io.size(2, (int)std::min(200000LL, left - reserve), "n"); io.eoln();
        left -= n;
        auto a = io.array(n, 0LL, (1LL << 18) - 1, "a"); io.eoln();
    }
    io.eof();
}
