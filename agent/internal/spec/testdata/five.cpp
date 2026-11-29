#include "io.hpp"

// Five positive integers up to 10^6 on one line. Both modes execute these
// exact calls; there is deliberately no validate/generate pair to drift apart.
void spec(IO& io) {
    const long long limit = 1000000;
    auto values = io.array(5, 1, limit, "value");
    io.eoln();
    io.ensure(values.size() == 5, "exactly five values");
    io.eof();
}
