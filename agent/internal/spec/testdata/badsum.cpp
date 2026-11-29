#include "io.hpp"
#include <algorithm>
// The task-5 mistake: a sum budget enforced only under is_gen().
void spec(IO& io) {
    int t = io.size(1, 10000, "t");
    io.eoln();
    long long total_n = 0;
    for (int i = 0; i < t; i++) {
        int n;
        if (io.is_gen()) {
            long long remaining = 200000 - total_n;
            int max_n = (int)std::min(200000LL, remaining);
            if (max_n < 2) max_n = 2;
            n = io.size(2, max_n, "n");
        } else {
            n = io.size(2, 200000, "n");
        }
        io.eoln();
        total_n += n;
        auto a = io.array(n, 0LL, (1LL << 18) - 1, "a");
        io.eoln();
    }
    io.eof();
}
