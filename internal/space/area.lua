-- Adds to the sum of an area while it is kept, and leaves the end of its life as it is.
if redis.call('EXISTS', KEYS[1]) == 1 then
  return redis.call('INCRBY', KEYS[1], ARGV[1])
end
return 0
