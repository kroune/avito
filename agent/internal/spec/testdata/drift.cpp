#include "io.hpp"

// Deliberately broken fixture: an exceptional generation branch bypasses the
// declared lower bound. The mechanical floor must catch the cross-mode drift.
void spec(IO& io) {
    std::vector<long long> values;
    if (io.is_gen() && io.profile() == "tiny") {
        for (int i = 0; i < 5; ++i) {
            long long value = i == 0 ? 0 : 1;
            values.push_back(value);
            io.write_integer(value);
        }
    } else {
        values = io.array(5, 1, 1000000, "value");
    }
    io.eoln();
    io.ensure(values.size() == 5, "exactly five values");
    io.eof();
}
