#include "io.hpp"

void spec(IO& io) {
    auto sign = io.token(1, 1, "+", "sign");
    io.eoln();
    io.ensure(sign == "+", "the declared token is a plus sign");
    io.eof();
}
