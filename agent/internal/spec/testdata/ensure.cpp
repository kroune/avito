#include "io.hpp"

void spec(IO& io) {
    int n = 0;
    std::vector<long long> values;
    if (io.is_gen() && io.profile() == "degenerate") {
        // Exceptional constructive branch: a valid even-sum case without
        // relying on rejection sampling. Validation still uses the same body.
        n = 2;
        io.write_integer(n);
        io.eoln();
        io.write_integer(1);
        io.write_integer(1);
        io.eoln();
        values = {1, 1};
    } else {
        n = io.size(1, 8, "n");
        io.eoln();
        values = io.array(n, 1, 20, "value");
        io.eoln();
    }
    long long sum = 0;
    for (long long value : values) {
        sum += value;
    }
    io.ensure(sum % 2 == 0, "the sum must be even");
    io.eof();
}
